package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"contextos/internal/db"
	"contextos/internal/gitidx"
	"contextos/internal/model"
	"contextos/internal/textutil"
)

func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func hashID(v string) string {
	h := sha256.Sum256([]byte(v))
	return hex.EncodeToString(h[:])[:20]
}

func nullIfEmpty(v string) any {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	return v
}

// SQLiteStore implements the Store interface on top of SQLite with WAL mode and FTS5.
type SQLiteStore struct {
	DB *db.DB
}

// NewSQLiteStore opens or initializes an SQLiteStore.
func NewSQLiteStore(dbPath string) (*SQLiteStore, error) {
	d, err := db.Open(dbPath)
	if err != nil {
		return nil, err
	}
	if err := db.Init(d); err != nil {
		d.Close()
		return nil, err
	}
	return &SQLiteStore{DB: d}, nil
}

func (s *SQLiteStore) Close() error {
	if s != nil && s.DB != nil {
		s.DB.Close()
		s.DB = nil
	}
	return nil
}

func (s *SQLiteStore) GetOrCreateRepo(path, name, revision, branch, worktreeHash string) (string, error) {
	rows, err := s.DB.Query(`SELECT id FROM repositories WHERE path=?`, path)
	if err != nil {
		return "", err
	}
	if len(rows) > 0 {
		return rows[0][0], nil
	}
	if _, err := s.DB.Exec(`INSERT INTO repositories(path,name,revision,branch,worktree_hash,indexed_at) VALUES(?,?,?,?,?,?)`, path, name, revision, branch, worktreeHash, now()); err != nil {
		return "", err
	}
	rows, err = s.DB.Query(`SELECT id FROM repositories WHERE path=?`, path)
	if err != nil || len(rows) == 0 {
		return "", fmt.Errorf("repository insert failed: %v", err)
	}
	return rows[0][0], nil
}

func (s *SQLiteStore) UpdateRepo(repoID, revision, branch, worktreeHash string) error {
	_, err := s.DB.Exec(`UPDATE repositories SET revision=?,branch=?,worktree_hash=?,indexed_at=? WHERE id=?`, revision, branch, worktreeHash, now(), repoID)
	return err
}

func (s *SQLiteStore) AddRevision(repoID, revision, branch string) error {
	_, err := s.DB.Exec(`INSERT OR IGNORE INTO revisions(repo_id,revision,branch,observed_at) VALUES(?,?,?,?)`, repoID, revision, branch, now())
	return err
}

func (s *SQLiteStore) SaveNodesAndEdges(repoID string, files []gitidx.SourceFile, syms []gitidx.Symbol, edges []EdgeRecord) error {
	_, _ = s.DB.Exec(`DELETE FROM edges WHERE src_id IN (SELECT id FROM nodes WHERE repo_id=?) OR dst_id IN (SELECT id FROM nodes WHERE repo_id=?)`, repoID, repoID)
	_, _ = s.DB.Exec(`DELETE FROM nodes WHERE repo_id=?`, repoID)

	// O3: Precompute static graph topology features at index time
	inDeg := make(map[string]int)
	outDeg := make(map[string]int)
	fanIn := make(map[string]map[string]bool)
	fanOut := make(map[string]map[string]bool)
	testCounts := make(map[string]int)

	for _, e := range edges {
		outDeg[e.SrcID]++
		inDeg[e.DstID]++
		if fanIn[e.DstID] == nil {
			fanIn[e.DstID] = make(map[string]bool)
		}
		fanIn[e.DstID][e.SrcID] = true
		if fanOut[e.SrcID] == nil {
			fanOut[e.SrcID] = make(map[string]bool)
		}
		fanOut[e.SrcID][e.DstID] = true

		if strings.Contains(e.Kind, "test") || strings.Contains(e.SrcID, "test") {
			testCounts[e.DstID]++
		}
	}

	maxDeg := 1
	for _, d := range inDeg {
		if d > maxDeg {
			maxDeg = d
		}
	}

	for _, f := range files {
		nodeID := hashID("file|" + f.Path)
		ind := inDeg[nodeID]
		oud := outDeg[nodeID]
		fi := len(fanIn[nodeID])
		fo := len(fanOut[nodeID])
		tc := testCounts[nodeID]
		cent := float64(ind+oud) / float64(maxDeg+1)

		if _, err := s.DB.Exec(`INSERT OR IGNORE INTO nodes(repo_id,kind,path,name,start_line,end_line,signature,content_hash,in_degree,out_degree,fan_in,fan_out,test_count,package_degree,centrality) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, repoID, "file", f.Path, filepath.Base(f.Path), 1, f.Lines, "", f.Hash, ind, oud, fi, fo, tc, 0, cent); err != nil {
			return err
		}
	}
	for _, x := range syms {
		nodeID := hashID("sym|" + x.Path + "|" + x.Name)
		ind := inDeg[nodeID]
		oud := outDeg[nodeID]
		fi := len(fanIn[nodeID])
		fo := len(fanOut[nodeID])
		tc := testCounts[nodeID]
		cent := float64(ind+oud) / float64(maxDeg+1)

		if _, err := s.DB.Exec(`INSERT OR IGNORE INTO nodes(repo_id,kind,path,name,start_line,end_line,signature,content_hash,in_degree,out_degree,fan_in,fan_out,test_count,package_degree,centrality) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, repoID, x.Kind, x.Path, x.Name, x.Start, x.End, x.Signature, x.Hash, ind, oud, fi, fo, tc, 0, cent); err != nil {
			return err
		}
	}
	for _, e := range edges {
		_, _ = s.DB.Exec(`INSERT OR IGNORE INTO edges(src_id,dst_id,kind) VALUES(?,?,?)`, e.SrcID, e.DstID, e.Kind)
	}
	return nil
}

func (s *SQLiteStore) scanNodeRows(rows []db.Row, repoID string) []NodeRecord {
	out := make([]NodeRecord, 0, len(rows))
	for _, r := range rows {
		st, _ := strconv.Atoi(r[4])
		en, _ := strconv.Atoi(r[5])
		n := NodeRecord{
			ID:          r[0],
			RepoID:      repoID,
			Kind:        r[1],
			Path:        r[2],
			Name:        r[3],
			StartLine:   st,
			EndLine:     en,
			Signature:   r[6],
			ContentHash: r[7],
		}
		if len(r) > 8 {
			n.InDegree, _ = strconv.Atoi(r[8])
		}
		if len(r) > 9 {
			n.OutDegree, _ = strconv.Atoi(r[9])
		}
		if len(r) > 10 {
			n.FanIn, _ = strconv.Atoi(r[10])
		}
		if len(r) > 11 {
			n.FanOut, _ = strconv.Atoi(r[11])
		}
		if len(r) > 12 {
			n.TestCount, _ = strconv.Atoi(r[12])
		}
		if len(r) > 13 {
			n.PackageDegree, _ = strconv.Atoi(r[13])
		}
		if len(r) > 14 {
			n.Centrality, _ = strconv.ParseFloat(r[14], 64)
		}
		out = append(out, n)
	}
	return out
}

const nodeColumnsSQL = `id,kind,path,name,COALESCE(start_line,1),COALESCE(end_line,1),COALESCE(signature,''),COALESCE(content_hash,''),COALESCE(in_degree,0),COALESCE(out_degree,0),COALESCE(fan_in,0),COALESCE(fan_out,0),COALESCE(test_count,0),COALESCE(package_degree,0),COALESCE(centrality,0.0)`

func (s *SQLiteStore) ListNodes(repoID string) ([]NodeRecord, error) {
	rows, err := s.DB.Query(`SELECT ` + nodeColumnsSQL + ` FROM nodes WHERE repo_id=?`, repoID)
	if err != nil {
		return nil, err
	}
	return s.scanNodeRows(rows, repoID), nil
}

func (s *SQLiteStore) CountNodes(repoID string) (int, error) {
	rows, err := s.DB.Query(`SELECT COUNT(*) FROM nodes WHERE repo_id=?`, repoID)
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	return strconv.Atoi(rows[0][0])
}

func (s *SQLiteStore) LookupAdjacentEdges(repoID string, nodeIDs []string) ([]EdgeRecord, error) {
	if len(nodeIDs) == 0 {
		return nil, nil
	}
	if len(nodeIDs) > 100 {
		nodeIDs = nodeIDs[:100]
	}
	placeholders := make([]string, len(nodeIDs))
	args := make([]any, 0, len(nodeIDs)*2)
	for i, id := range nodeIDs {
		placeholders[i] = "?"
		args = append(args, id)
	}
	for _, id := range nodeIDs {
		args = append(args, id)
	}
	inList := strings.Join(placeholders, ",")
	q := fmt.Sprintf(`SELECT src_id, dst_id, kind FROM edges WHERE src_id IN (%s) OR dst_id IN (%s)`, inList, inList)
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	out := make([]EdgeRecord, 0, len(rows))
	for _, r := range rows {
		if len(r) >= 3 {
			out = append(out, EdgeRecord{
				SrcID: r[0],
				DstID: r[1],
				Kind:  r[2],
			})
		}
	}
	return out, nil
}

func (s *SQLiteStore) LookupNodesByIDs(repoID string, nodeIDs []string) ([]NodeRecord, error) {
	if len(nodeIDs) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(nodeIDs))
	args := make([]any, 0, len(nodeIDs)+1)
	args = append(args, repoID)
	for i, id := range nodeIDs {
		placeholders[i] = "?"
		args = append(args, id)
	}
	qSQL := `SELECT ` + nodeColumnsSQL + ` FROM nodes WHERE repo_id=? AND id IN (` + strings.Join(placeholders, ",") + `)`
	rows, err := s.DB.Query(qSQL, args...)
	if err != nil {
		return nil, err
	}
	return s.scanNodeRows(rows, repoID), nil
}

func (s *SQLiteStore) LookupSymbol(repoID string, name string) ([]NodeRecord, error) {
	rows, err := s.DB.Query(`SELECT ` + nodeColumnsSQL + ` FROM nodes WHERE repo_id=? AND name=? COLLATE NOCASE`, repoID, name)
	if err != nil {
		return nil, err
	}
	return s.scanNodeRows(rows, repoID), nil
}

func (s *SQLiteStore) LookupQualifiedSymbol(repoID string, qualifiedName string) ([]NodeRecord, error) {
	parts := strings.Split(qualifiedName, ".")
	if len(parts) >= 2 {
		pkgOrType := parts[len(parts)-2]
		symName := parts[len(parts)-1]
		rows, err := s.DB.Query(`SELECT `+nodeColumnsSQL+` FROM nodes WHERE repo_id=? AND name=? COLLATE NOCASE AND (path LIKE ? OR signature LIKE ?)`, repoID, symName, "%"+pkgOrType+"%", "%"+pkgOrType+"%")
		if err == nil && len(rows) > 0 {
			return s.scanNodeRows(rows, repoID), nil
		}
	}
	sym := qualifiedName
	if len(parts) > 0 {
		sym = parts[len(parts)-1]
	}
	return s.LookupSymbol(repoID, sym)
}

// LookupExactPath returns nodes whose path exactly matches the given repository-relative path.
func (s *SQLiteStore) LookupExactPath(repoID string, path string) ([]NodeRecord, error) {
	rows, err := s.DB.Query(`SELECT `+nodeColumnsSQL+` FROM nodes WHERE repo_id=? AND path=?`, repoID, path)
	if err != nil {
		return nil, err
	}
	return s.scanNodeRows(rows, repoID), nil
}

// LookupBasename returns file nodes whose filename matches the given basename.
func (s *SQLiteStore) LookupBasename(repoID string, basename string) ([]NodeRecord, error) {
	rows, err := s.DB.Query(`SELECT `+nodeColumnsSQL+` FROM nodes WHERE repo_id=? AND name=? COLLATE NOCASE`, repoID, basename)
	if err != nil {
		return nil, err
	}
	// Further filter: name must match the file basename, not just any node name
	all := s.scanNodeRows(rows, repoID)
	out := all[:0]
	for _, n := range all {
		if n.Kind == "file" {
			out = append(out, n)
		}
	}
	// If no file nodes with exact name, return all (covers partial matches)
	if len(out) == 0 {
		return all, nil
	}
	return out, nil
}

func (s *SQLiteStore) LookupPath(repoID string, path string) ([]NodeRecord, error) {
	rows, err := s.DB.Query(`SELECT `+nodeColumnsSQL+` FROM nodes WHERE repo_id=? AND (path=? OR path LIKE ?)`, repoID, path, path+"/%")
	if err == nil && len(rows) > 0 {
		return s.scanNodeRows(rows, repoID), nil
	}
	rows, err = s.DB.Query(`SELECT `+nodeColumnsSQL+` FROM nodes WHERE repo_id=? AND path LIKE ?`, repoID, "%"+path+"%")
	if err != nil {
		return nil, err
	}
	return s.scanNodeRows(rows, repoID), nil
}


func (s *SQLiteStore) LookupPackage(repoID string, pkg string) ([]NodeRecord, error) {
	pattern := "%" + pkg + "/%"
	pattern2 := "%/" + pkg + ".%"
	rows, err := s.DB.Query(`SELECT `+nodeColumnsSQL+` FROM nodes WHERE repo_id=? AND (path LIKE ? OR path LIKE ?)`, repoID, pattern, pattern2)
	if err != nil {
		return nil, err
	}
	return s.scanNodeRows(rows, repoID), nil
}

func (s *SQLiteStore) SearchCodeCandidates(repoID string, query string, scope string, limit int) ([]NodeRecord, error) {
	if limit <= 0 {
		limit = 50
	}
	classified := textutil.ClassifyQueryTokens(query)
	prioritizedTokens := textutil.ExtractPrioritizedTokens(query)

	if len(prioritizedTokens) == 0 {
		var rows []db.Row
		var err error
		if scope != "" {
			rows, err = s.DB.Query(`SELECT `+nodeColumnsSQL+` FROM nodes WHERE repo_id=? AND path LIKE ? ORDER BY centrality DESC, in_degree DESC LIMIT ?`, repoID, "%"+scope+"%", limit)
		} else {
			rows, err = s.DB.Query(`SELECT `+nodeColumnsSQL+` FROM nodes WHERE repo_id=? ORDER BY centrality DESC, in_degree DESC LIMIT ?`, repoID, limit)
		}
		if err != nil {
			return nil, err
		}
		return s.scanNodeRows(rows, repoID), nil
	}

	seenIDs := make(map[string]bool)
	var collected []NodeRecord

	// 0. High-Priority Direct Path/Basename Matching for exact file/path references (R18.1 §6 & §8)
	for _, ct := range classified {
		if ct.Class == textutil.ClassPathFilename {
			base := filepath.Base(ct.Text)
			pathRows, err := s.DB.Query(`SELECT `+nodeColumnsSQL+` FROM nodes WHERE repo_id=? AND (path=? OR name=? COLLATE NOCASE) ORDER BY centrality DESC LIMIT ?`, repoID, ct.Text, base, limit)
			if err == nil {
				for _, n := range s.scanNodeRows(pathRows, repoID) {
					if !seenIDs[n.ID] {
						seenIDs[n.ID] = true
						collected = append(collected, n)
						if len(collected) >= limit {
							return collected, nil
						}
					}
				}
			}
		}
	}

	// 1. Exact symbol / identifier / filename matches via batched IN query (R18.1 §8)
	var exactBatch []string
	seenExact := make(map[string]bool)
	for _, tok := range prioritizedTokens {
		if len(tok) >= 2 && !isStoreStopWord(tok) && !seenExact[strings.ToLower(tok)] {
			seenExact[strings.ToLower(tok)] = true
			exactBatch = append(exactBatch, tok)
			if len(exactBatch) >= 16 {
				break
			}
		}
	}

	if len(exactBatch) > 0 {
		placeholders := make([]string, len(exactBatch))
		args := make([]any, 0, len(exactBatch)+2)
		args = append(args, repoID)
		for i, tok := range exactBatch {
			placeholders[i] = "?"
			args = append(args, tok)
		}
		args = append(args, limit)
		qSQL := `SELECT ` + nodeColumnsSQL + ` FROM nodes WHERE repo_id=? AND name IN (` + strings.Join(placeholders, ",") + `) ORDER BY centrality DESC LIMIT ?`
		rows, err := s.DB.Query(qSQL, args...)
		if err == nil {
			for _, n := range s.scanNodeRows(rows, repoID) {
				if !seenIDs[n.ID] {
					seenIDs[n.ID] = true
					collected = append(collected, n)
					if len(collected) >= limit {
						return collected, nil
					}
				}
			}
		}
	}

	// 2. Prefix and path matching for tokens via batched OR query with priority budgeting (R18.1 §7 & §10)
	if len(collected) < limit {
		var pfxClauses []string
		var pfxArgs []any
		pfxArgs = append(pfxArgs, repoID)
		for _, tok := range prioritizedTokens {
			if len(tok) < 3 || isStoreStopWord(tok) {
				continue
			}
			pfxClauses = append(pfxClauses, "name LIKE ? OR path LIKE ?")
			pfxArgs = append(pfxArgs, tok+"%", "%/"+strings.ToLower(tok)+"%")
			if len(pfxClauses) >= 6 {
				break
			}
		}
		if len(pfxClauses) > 0 {
			pfxArgs = append(pfxArgs, limit-len(collected))
			pfxSQL := `SELECT ` + nodeColumnsSQL + ` FROM nodes WHERE repo_id=? AND (` + strings.Join(pfxClauses, " OR ") + `) ORDER BY centrality DESC LIMIT ?`
			pfxRows, pfxErr := s.DB.Query(pfxSQL, pfxArgs...)
			if pfxErr == nil {
				for _, n := range s.scanNodeRows(pfxRows, repoID) {
					if !seenIDs[n.ID] {
						seenIDs[n.ID] = true
						collected = append(collected, n)
						if len(collected) >= limit {
							return collected, nil
						}
					}
				}
			}
		}
	}

	// 3. Lexical substring match if more candidates needed (R18.1 §10)
	if len(collected) < limit && len(collected) < 10 {
		subLimit := limit - len(collected)
		if subLimit > 10 {
			subLimit = 10
		}
		var clauses []string
		var args []any
		args = append(args, repoID)
		if scope != "" {
			clauses = append(clauses, "path LIKE ?")
			args = append(args, "%"+scope+"%")
		}

		var tokClauses []string
		for _, tok := range prioritizedTokens {
			if len(tok) < 3 || isStoreStopWord(tok) {
				continue
			}
			tokClauses = append(tokClauses, "(signature LIKE ? OR path LIKE ?)")
			args = append(args, "%"+tok+"%", "%"+tok+"%")
			if len(tokClauses) >= 2 {
				break
			}
		}

		if len(tokClauses) > 0 {
			clauses = append(clauses, "("+strings.Join(tokClauses, " OR ")+")")
			qSQL := `SELECT ` + nodeColumnsSQL + ` FROM nodes WHERE repo_id=? AND ` + strings.Join(clauses, " AND ") + ` ORDER BY centrality DESC, (in_degree + out_degree) DESC` + fmt.Sprintf(" LIMIT %d", subLimit)
			rows, err := s.DB.Query(qSQL, args...)
			if err == nil {
				for _, n := range s.scanNodeRows(rows, repoID) {
					if !seenIDs[n.ID] {
						seenIDs[n.ID] = true
						collected = append(collected, n)
					}
				}
			}
		}
	}

	return collected, nil
}


func (s *SQLiteStore) ListEdges(repoID string) ([]EdgeRecord, error) {
	rows, err := s.DB.Query(`SELECT src_id, dst_id, kind FROM edges WHERE src_id IN (SELECT id FROM nodes WHERE repo_id=?)`, repoID)
	if err != nil {
		return nil, err
	}
	out := make([]EdgeRecord, 0, len(rows))
	for _, r := range rows {
		out = append(out, EdgeRecord{
			SrcID: r[0],
			DstID: r[1],
			Kind:  r[2],
		})
	}
	return out, nil
}

func (s *SQLiteStore) UpdateNodesAndEdges(repoID string, files []gitidx.SourceFile, syms []gitidx.Symbol, deletedPaths []string, edges []EdgeRecord) error {
	for _, p := range deletedPaths {
		_, _ = s.DB.Exec(`DELETE FROM nodes WHERE repo_id=? AND path=?`, repoID, p)
	}
	for _, f := range files {
		_, _ = s.DB.Exec(`DELETE FROM nodes WHERE repo_id=? AND path=?`, repoID, f.Path)
		_, _ = s.DB.Exec(`INSERT OR REPLACE INTO nodes(repo_id,kind,path,name,start_line,end_line,signature,content_hash) VALUES(?,?,?,?,?,?,?,?)`,
			repoID, "file", f.Path, filepath.Base(f.Path), 1, f.Lines, "", f.Hash)
	}
	for _, x := range syms {
		_, _ = s.DB.Exec(`INSERT OR REPLACE INTO nodes(repo_id,kind,path,name,start_line,end_line,signature,content_hash) VALUES(?,?,?,?,?,?,?,?)`,
			repoID, x.Kind, x.Path, x.Name, x.Start, x.End, x.Signature, x.Hash)
	}
	if edges != nil {
		_, _ = s.DB.Exec(`DELETE FROM edges WHERE src_id IN (SELECT id FROM nodes WHERE repo_id=?) OR dst_id IN (SELECT id FROM nodes WHERE repo_id=?)`, repoID, repoID)
		for _, e := range edges {
			_, _ = s.DB.Exec(`INSERT OR IGNORE INTO edges(src_id,dst_id,kind) VALUES(?,?,?)`, e.SrcID, e.DstID, e.Kind)
		}
	}
	return nil
}

func (s *SQLiteStore) Remember(repoID string, mem model.Memory, provenance []string) (model.Memory, error) {
	kind := mem.Kind
	if kind == "" {
		kind = "fact"
	}
	auth := mem.Authority
	if auth == "" {
		auth = "inference"
	}
	scope := mem.Scope
	if scope == "" {
		scope = "repo"
	}
	id := mem.ID
	if id == "" {
		id = hashID(strings.ToLower(kind) + "|" + strings.TrimSpace(mem.Content))
	}
	tok := mem.TokenCost
	if tok <= 0 {
		tok = textutil.EstimateTokens(mem.Content)
	}
	tm := now()
	if mem.CreatedAt == "" {
		mem.CreatedAt = tm
	}
	if mem.ValidAt == "" {
		mem.ValidAt = mem.CreatedAt
	}
	taintedInt := 0
	if mem.Tainted {
		taintedInt = 1
	}

	_, err := s.DB.Exec(`INSERT OR REPLACE INTO memories(id,repo_id,work_item_id,kind,content,scope,valid_from_revision,invalidated_at_revision,valid_at,invalid_at,expired_at,authority,origin_event_type,source_trust,tainted,confidence,token_cost,created_at,updated_at,reuse_count,last_accessed_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		id, repoID, nil, kind, mem.Content, scope, mem.ValidFromRevision, nullIfEmpty(mem.InvalidatedAtRevision), nullIfEmpty(mem.ValidAt), nullIfEmpty(mem.InvalidAt), nullIfEmpty(mem.ExpiredAt), auth, nullIfEmpty(mem.OriginEventType), nullIfEmpty(mem.SourceTrust), taintedInt, mem.Confidence, tok, mem.CreatedAt, tm, mem.ReuseCount, nullIfEmpty(mem.LastAccessedAt))
	if err != nil {
		return model.Memory{}, err
	}
	_, _ = s.DB.Exec(`DELETE FROM memory_fts WHERE memory_id=?`, id)
	_, _ = s.DB.Exec(`INSERT INTO memory_fts(memory_id,content,kind) VALUES(?,?,?)`, id, mem.Content, kind)
	_, _ = s.DB.Exec(`DELETE FROM evidence WHERE memory_id=?`, id)
	for _, p := range provenance {
		parts := strings.SplitN(p, "|", 2)
		st, src := parts[0], p
		if len(parts) == 2 {
			src = parts[1]
		}
		_, _ = s.DB.Exec(`INSERT INTO evidence(memory_id,source,source_type,revision) VALUES(?,?,?,?)`, id, src, st, mem.ValidFromRevision)
	}
	_, _ = s.DB.Exec(`INSERT OR REPLACE INTO claims(id,memory_id,claim,authority,confidence,created_at) VALUES(?,?,?,?,?,?)`, hashID("claim|"+id+"|"+mem.Content), id, mem.Content, auth, mem.Confidence, tm)

	mem.ID = id
	mem.Kind = kind
	mem.Authority = auth
	mem.Scope = scope
	mem.TokenCost = tok
	return mem, nil
}

func (s *SQLiteStore) ListMemories(repoID string, limit int) ([]model.Memory, error) {
	if limit <= 0 {
		limit = 64
	}
	rows, err := s.DB.Query(`SELECT id,kind,content,scope,COALESCE(valid_from_revision,''),COALESCE(invalidated_at_revision,''),authority,confidence,token_cost,reuse_count,COALESCE(last_accessed_at,''),COALESCE((SELECT source FROM evidence e WHERE e.memory_id=memories.id ORDER BY e.id DESC LIMIT 1),''),COALESCE(valid_at,''),COALESCE(invalid_at,''),COALESCE(created_at,''),COALESCE(expired_at,''),COALESCE(origin_event_type,''),COALESCE(source_trust,''),COALESCE(tainted,0) FROM memories WHERE repo_id=? ORDER BY updated_at DESC LIMIT ?`, repoID, limit)
	if err != nil {
		return nil, err
	}
	return scanMemories(rows), nil
}

func (s *SQLiteStore) SearchMemories(repoID string, task string, limit int) ([]model.Memory, error) {
	if limit <= 0 {
		limit = 64
	}
	terms := textutil.Tokens(task)
	var rows []db.Row
	var err error
	if len(terms) > 0 {
		var b strings.Builder
		for i, t := range terms {
			if i > 0 {
				b.WriteString(" OR ")
			}
			b.WriteString(t)
			b.WriteString("*")
		}
		rows, err = s.DB.Query(`SELECT m.id,m.kind,m.content,m.scope,COALESCE(m.valid_from_revision,''),COALESCE(m.invalidated_at_revision,''),m.authority,m.confidence,m.token_cost,m.reuse_count,COALESCE(m.last_accessed_at,''),COALESCE((SELECT source FROM evidence e WHERE e.memory_id=m.id ORDER BY e.id DESC LIMIT 1),''),COALESCE(m.valid_at,''),COALESCE(m.invalid_at,''),COALESCE(m.created_at,''),COALESCE(m.expired_at,''),COALESCE(m.origin_event_type,''),COALESCE(m.source_trust,''),COALESCE(m.tainted,0) FROM memory_fts f JOIN memories m ON f.memory_id=m.id WHERE m.repo_id=? AND memory_fts MATCH ? LIMIT ?`, repoID, b.String(), limit)
	}
	if err != nil || len(rows) == 0 {
		return s.ListMemories(repoID, limit)
	}
	return scanMemories(rows), nil
}

func scanMemories(rows []db.Row) []model.Memory {
	out := make([]model.Memory, 0, len(rows))
	for _, r := range rows {
		conf, _ := strconv.ParseFloat(r[7], 64)
		tok, _ := strconv.Atoi(r[8])
		reuse, _ := strconv.Atoi(r[9])
		src := r[11]
		if src == "" {
			src = "memory:" + r[1]
		}
		mem := model.Memory{
			ID:                    r[0],
			Kind:                  r[1],
			Content:               r[2],
			Scope:                 r[3],
			ValidFromRevision:     r[4],
			InvalidatedAtRevision: r[5],
			Authority:             r[6],
			Confidence:            conf,
			TokenCost:             tok,
			ReuseCount:            reuse,
			LastAccessedAt:        r[10],
			Source:                src,
		}
		if len(r) >= 19 {
			mem.ValidAt = r[12]
			mem.InvalidAt = r[13]
			mem.CreatedAt = r[14]
			mem.ExpiredAt = r[15]
			mem.OriginEventType = r[16]
			mem.SourceTrust = r[17]
			mem.Tainted = r[18] == "1" || strings.EqualFold(r[18], "true")
		}
		out = append(out, mem)
	}
	return out
}

func (s *SQLiteStore) Invalidate(repoID, id, currentRevision string) error {
	tm := now()
	_, err := s.DB.Exec(`UPDATE memories SET invalidated_at_revision=?,invalid_at=COALESCE(invalid_at,?),expired_at=COALESCE(expired_at,?),updated_at=? WHERE id=? AND repo_id=?`, currentRevision, tm, tm, tm, id, repoID)
	return err
}

func (s *SQLiteStore) Validate(repoID, id string) error {
	_, err := s.DB.Exec(`UPDATE memories SET invalidated_at_revision=NULL,updated_at=? WHERE id=? AND repo_id=?`, now(), id, repoID)
	return err
}

func (s *SQLiteStore) InvalidateByGitChange(repoID string) error {
	_, err := s.DB.Exec(`UPDATE memories SET updated_at=? WHERE repo_id=? AND invalidated_at_revision IS NULL AND authority IN ('source','commit')`, now(), repoID)
	return err
}

func (s *SQLiteStore) IncrementMemoryReuse(repoID, id string) error {
	_, err := s.DB.Exec(`UPDATE memories SET reuse_count=reuse_count+1,last_accessed_at=? WHERE id=? AND repo_id=?`, now(), id, repoID)
	return err
}

func (s *SQLiteStore) CurrentWorkItem(repoID string) (*model.WorkItem, error) {
	rows, err := s.DB.Query(`SELECT id,title,status,branch,created_at,updated_at FROM work_items WHERE repo_id=? AND status='active' ORDER BY updated_at DESC LIMIT 1`, repoID)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	r := rows[0]
	return &model.WorkItem{ID: r[0], Title: r[1], Status: r[2], Branch: r[3], CreatedAt: r[4], UpdatedAt: r[5]}, nil
}

func (s *SQLiteStore) SetWorkItem(repoID string, title string, branch string) (*model.WorkItem, error) {
	tm := now()
	_, _ = s.DB.Exec(`UPDATE work_items SET status='paused',updated_at=? WHERE repo_id=? AND status='active'`, tm, repoID)
	id := hashID(title + "|" + tm)
	_, err := s.DB.Exec(`INSERT OR REPLACE INTO work_items(id,repo_id,title,status,branch,created_at,updated_at) VALUES(?,?,?,?,?,?,?)`, id, repoID, strings.TrimSpace(title), "active", branch, tm, tm)
	if err != nil {
		return nil, err
	}
	return &model.WorkItem{ID: id, Title: strings.TrimSpace(title), Status: "active", Branch: branch, CreatedAt: tm, UpdatedAt: tm}, nil
}

func (s *SQLiteStore) StartSession(repoID, sessionID, workID, agent string) error {
	_, err := s.DB.Exec(`INSERT INTO sessions(id,repo_id,work_item_id,agent,started_at) VALUES(?,?,?,?,?)`, sessionID, repoID, nullIfEmpty(workID), agent, now())
	return err
}

func (s *SQLiteStore) EndSession(repoID, sessionID string) error {
	_, err := s.DB.Exec(`UPDATE sessions SET ended_at=? WHERE id=? AND repo_id=?`, now(), sessionID, repoID)
	return err
}

func (s *SQLiteStore) LatestSession(repoID string) (*model.Session, error) {
	rows, err := s.DB.Query(`SELECT id,agent,COALESCE(work_item_id,''),started_at,COALESCE(ended_at,'') FROM sessions WHERE repo_id=? ORDER BY started_at DESC LIMIT 1`, repoID)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	r := rows[0]
	return &model.Session{ID: r[0], Agent: r[1], WorkItem: r[2], StartedAt: r[3], EndedAt: r[4]}, nil
}

func (s *SQLiteStore) AddEvent(repoID, sessionID, eventType string, payload string) error {
	_, err := s.DB.Exec(`INSERT INTO events(session_id,repo_id,event_type,payload,created_at) VALUES(?,?,?,?,?)`, nullIfEmpty(sessionID), repoID, eventType, payload, now())
	return err
}

func (s *SQLiteStore) ListEvents(sessionID string, limit int) ([]EventRecord, error) {
	if limit <= 0 {
		limit = 30
	}
	var rows []db.Row
	var err error
	if sessionID == "" {
		// When no session ID specified, return all recent events
		rows, err = s.DB.Query(`SELECT id,COALESCE(session_id,''),COALESCE(repo_id,''),event_type,payload,created_at FROM events ORDER BY id DESC LIMIT ?`, limit)
	} else {
		rows, err = s.DB.Query(`SELECT id,COALESCE(session_id,''),COALESCE(repo_id,''),event_type,payload,created_at FROM events WHERE session_id=? ORDER BY id DESC LIMIT ?`, sessionID, limit)
	}
	if err != nil {
		return nil, err
	}
	out := make([]EventRecord, 0, len(rows))
	for _, r := range rows {
		id, _ := strconv.ParseInt(r[0], 10, 64)
		out = append(out, EventRecord{ID: id, SessionID: r[1], RepoID: r[2], EventType: r[3], Payload: r[4], CreatedAt: r[5]})
	}
	return out, nil
}

func (s *SQLiteStore) SessionEventStats(sessionID string) (totalEvents int, invocations int, models map[string]int, err error) {
	models = make(map[string]int)
	var queryTotal, queryInvoc, queryPayloads string
	var args []any

	if sessionID == "" {
		queryTotal = `SELECT COUNT(*) FROM events`
		queryInvoc = `SELECT COUNT(*) FROM events WHERE event_type='PreInvocation'`
		queryPayloads = `SELECT payload FROM events WHERE payload LIKE '%modelName%' ORDER BY id DESC LIMIT 50`
	} else {
		queryTotal = `SELECT COUNT(*) FROM events WHERE session_id=?`
		queryInvoc = `SELECT COUNT(*) FROM events WHERE session_id=? AND event_type='PreInvocation'`
		queryPayloads = `SELECT payload FROM events WHERE session_id=? AND payload LIKE '%modelName%' ORDER BY id DESC LIMIT 50`
		args = []any{sessionID}
	}

	if rows, err := s.DB.Query(queryTotal, args...); err == nil && len(rows) > 0 {
		totalEvents, _ = strconv.Atoi(rows[0][0])
	}
	if rows, err := s.DB.Query(queryInvoc, args...); err == nil && len(rows) > 0 {
		invocations, _ = strconv.Atoi(rows[0][0])
	}
	if rows, err := s.DB.Query(queryPayloads, args...); err == nil {
		for _, r := range rows {
			var m map[string]any
			if json.Unmarshal([]byte(r[0]), &m) == nil {
				if mn, ok := m["modelName"].(string); ok && mn != "" {
					models[mn]++
				}
			}
		}
	}
	return totalEvents, invocations, models, nil
}

func (s *SQLiteStore) AddTrace(trace ContextTraceRecord) error {
	hitInt := 0
	if trace.CacheHit {
		hitInt = 1
	}
	_, err := s.DB.Exec(`INSERT INTO context_traces(repo_id,work_item_id,task,model,budget,selected_tokens,estimated_cost,cache_hit,decision_json,created_at) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		trace.RepoID, nullIfEmpty(trace.WorkItemID), trace.Task, trace.Model, trace.Budget, trace.SelectedTokens, trace.EstimatedCost, hitInt, trace.DecisionJSON, now())
	return err
}

func (s *SQLiteStore) LatestTrace(repoID string) (map[string]any, error) {
	rows, err := s.DB.Query(`SELECT task,COALESCE(model,''),budget,selected_tokens,estimated_cost,cache_hit,decision_json,created_at FROM context_traces WHERE repo_id=? ORDER BY id DESC LIMIT 1`, repoID)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return map[string]any{}, nil
	}
	r := rows[0]
	return map[string]any{"task": r[0], "model": r[1], "budget": r[2], "selected_tokens": r[3], "estimated_cost": r[4], "cache_hit": r[5], "decision_json": r[6], "created_at": r[7]}, nil
}

func (s *SQLiteStore) ImportMemory(repoID string, mem model.Memory, provenance []string) error {
	tm := now()
	created := mem.CreatedAt
	if created == "" {
		created = tm
	}
	validAt := mem.ValidAt
	if validAt == "" {
		validAt = created
	}
	taintedInt := 0
	if mem.Tainted {
		taintedInt = 1
	}
	tok := mem.TokenCost
	if tok <= 0 {
		tok = textutil.EstimateTokens(mem.Content)
	}
	_, err := s.DB.Exec(`INSERT OR REPLACE INTO memories(id,repo_id,work_item_id,kind,content,scope,valid_from_revision,invalidated_at_revision,valid_at,invalid_at,expired_at,authority,origin_event_type,source_trust,tainted,confidence,token_cost,created_at,updated_at,reuse_count,last_accessed_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		mem.ID, repoID, nil, mem.Kind, mem.Content, mem.Scope, mem.ValidFromRevision, nullIfEmpty(mem.InvalidatedAtRevision), nullIfEmpty(validAt), nullIfEmpty(mem.InvalidAt), nullIfEmpty(mem.ExpiredAt), mem.Authority, nullIfEmpty(mem.OriginEventType), nullIfEmpty(mem.SourceTrust), taintedInt, mem.Confidence, tok, created, tm, mem.ReuseCount, nullIfEmpty(mem.LastAccessedAt))
	if err != nil {
		return err
	}
	_, _ = s.DB.Exec(`DELETE FROM memory_fts WHERE memory_id=?`, mem.ID)
	_, _ = s.DB.Exec(`INSERT INTO memory_fts(memory_id,content,kind) VALUES(?,?,?)`, mem.ID, mem.Content, mem.Kind)
	return nil
}

func (s *SQLiteStore) ListWorkItems(repoID string) ([]model.WorkItem, error) {
	rows, err := s.DB.Query(`SELECT id,title,status,branch,created_at,updated_at FROM work_items WHERE repo_id=? ORDER BY created_at ASC`, repoID)
	if err != nil {
		return nil, err
	}
	out := make([]model.WorkItem, 0, len(rows))
	for _, r := range rows {
		out = append(out, model.WorkItem{ID: r[0], Title: r[1], Status: r[2], Branch: r[3], CreatedAt: r[4], UpdatedAt: r[5]})
	}
	return out, nil
}

func (s *SQLiteStore) ImportWorkItem(repoID string, item model.WorkItem) error {
	_, err := s.DB.Exec(`INSERT OR REPLACE INTO work_items(id,repo_id,title,status,branch,created_at,updated_at) VALUES(?,?,?,?,?,?,?)`,
		item.ID, repoID, item.Title, item.Status, item.Branch, item.CreatedAt, item.UpdatedAt)
	return err
}

func (s *SQLiteStore) ListSessions(repoID string) ([]model.Session, error) {
	var rows []db.Row
	var err error
	if repoID == "" || repoID == "all" {
		rows, err = s.DB.Query(`SELECT s.id,s.agent,COALESCE(s.work_item_id,''),s.started_at,COALESCE(s.ended_at,''),COALESCE(r.name,'') FROM sessions s LEFT JOIN repositories r ON s.repo_id=r.id ORDER BY s.started_at DESC`)
	} else {
		rows, err = s.DB.Query(`SELECT s.id,s.agent,COALESCE(s.work_item_id,''),s.started_at,COALESCE(s.ended_at,''),COALESCE(r.name,'') FROM sessions s LEFT JOIN repositories r ON s.repo_id=r.id WHERE s.repo_id=? ORDER BY s.started_at DESC`, repoID)
	}
	if err != nil {
		return nil, err
	}
	out := make([]model.Session, 0, len(rows))
	for _, r := range rows {
		repoName := ""
		if len(r) > 5 {
			repoName = r[5]
		}
		out = append(out, model.Session{ID: r[0], Agent: r[1], WorkItem: r[2], StartedAt: r[3], EndedAt: r[4], Repo: repoName})
	}
	return out, nil
}

func (s *SQLiteStore) ImportSession(repoID string, sess model.Session) error {
	_, err := s.DB.Exec(`INSERT OR REPLACE INTO sessions(id,repo_id,work_item_id,agent,started_at,ended_at) VALUES(?,?,?,?,?,?)`,
		sess.ID, repoID, nullIfEmpty(sess.WorkItem), sess.Agent, sess.StartedAt, nullIfEmpty(sess.EndedAt))
	return err
}

func (s *SQLiteStore) ListTraces(repoID string, limit int) ([]ContextTraceRecord, error) {
	if limit <= 0 {
		limit = 1000
	}
	var rows []db.Row
	var err error
	if repoID == "" || repoID == "all" {
		rows, err = s.DB.Query(`SELECT id,repo_id,COALESCE(work_item_id,''),task,COALESCE(model,''),budget,selected_tokens,estimated_cost,cache_hit,'',created_at FROM context_traces ORDER BY id DESC LIMIT ?`, limit)
	} else {
		rows, err = s.DB.Query(`SELECT id,repo_id,COALESCE(work_item_id,''),task,COALESCE(model,''),budget,selected_tokens,estimated_cost,cache_hit,'',created_at FROM context_traces WHERE repo_id=? ORDER BY id DESC LIMIT ?`, repoID, limit)
	}
	if err != nil {
		return nil, err
	}
	out := make([]ContextTraceRecord, 0, len(rows))
	for _, r := range rows {
		id, _ := strconv.ParseInt(r[0], 10, 64)
		bud, _ := strconv.Atoi(r[5])
		tok, _ := strconv.Atoi(r[6])
		cost, _ := strconv.ParseFloat(r[7], 64)
		out = append(out, ContextTraceRecord{
			ID:             id,
			RepoID:         r[1],
			WorkItemID:     r[2],
			Task:           r[3],
			Model:          r[4],
			Budget:         bud,
			SelectedTokens: tok,
			EstimatedCost:  cost,
			CacheHit:       r[8] == "1",
			DecisionJSON:   r[9],
			CreatedAt:      r[10],
		})
	}
	return out, nil
}

func (s *SQLiteStore) TraceStats(repoID string) (int, int, int, error) {
	rows, err := s.DB.Query(`SELECT COALESCE(SUM(selected_tokens),0),COALESCE(SUM(CASE WHEN cache_hit=1 THEN 1 ELSE 0 END),0),COUNT(*) FROM context_traces WHERE repo_id=?`, repoID)
	if err != nil || len(rows) == 0 {
		return 0, 0, 0, err
	}
	tok, _ := strconv.Atoi(rows[0][0])
	hit, _ := strconv.Atoi(rows[0][1])
	cnt, _ := strconv.Atoi(rows[0][2])
	return tok, hit, cnt, nil
}

func (s *SQLiteStore) GetCache(key, repoID, revision, worktreeHash string) (string, error) {
	rows, err := s.DB.Query(`SELECT plan_json FROM context_cache WHERE cache_key=? AND repo_id=? AND revision=? AND COALESCE(worktree_hash,'')=?`, key, repoID, revision, worktreeHash)
	if err != nil || len(rows) == 0 {
		return "", err
	}
	return rows[0][0], nil
}

func (s *SQLiteStore) PutCache(key, repoID, revision, worktreeHash, task, modelName string, budget int, planJSON string) error {
	_, err := s.DB.Exec(`INSERT OR REPLACE INTO context_cache(cache_key,repo_id,revision,worktree_hash,task_hash,model,budget,plan_json,created_at) VALUES(?,?,?,?,?,?,?,?,?)`,
		key, repoID, revision, worktreeHash, hashID(task), modelName, budget, planJSON, now())
	return err
}

func (s *SQLiteStore) IncrementCacheHit(key string) error {
	_, err := s.DB.Exec(`UPDATE context_cache SET hit_count=hit_count+1,last_hit_at=? WHERE cache_key=?`, now(), key)
	return err
}

func (s *SQLiteStore) Prune(opts PruneOptions) (PruneReport, error) {
	var rep PruneReport
	rep.DryRun = opts.DryRun

	if opts.CacheTTL <= 0 {
		opts.CacheTTL = 7 * 24 * time.Hour
	}
	cacheCutoff := time.Now().UTC().Add(-opts.CacheTTL).Format(time.RFC3339Nano)

	// 1. Cache pruning: entries for older revisions or past TTL
	cacheRows, err := s.DB.Query(`SELECT COUNT(*) FROM context_cache WHERE repo_id=? AND (revision != ? OR created_at < ?)`, opts.RepoID, opts.CurrentRevision, cacheCutoff)
	if err == nil && len(cacheRows) > 0 {
		rep.CacheEntriesPruned, _ = strconv.Atoi(cacheRows[0][0])
	}
	if !opts.DryRun && rep.CacheEntriesPruned > 0 {
		_, _ = s.DB.Exec(`DELETE FROM context_cache WHERE repo_id=? AND (revision != ? OR created_at < ?)`, opts.RepoID, opts.CurrentRevision, cacheCutoff)
	}

	// 2. Trace pruning: keep only MaxTraces (ring buffer)
	maxTraces := opts.MaxTraces
	if maxTraces <= 0 {
		maxTraces = 500
	}
	traceRows, err := s.DB.Query(`SELECT COUNT(*) FROM context_traces WHERE repo_id=? AND id NOT IN (SELECT id FROM context_traces WHERE repo_id=? ORDER BY id DESC LIMIT ?)`, opts.RepoID, opts.RepoID, maxTraces)
	if err == nil && len(traceRows) > 0 {
		rep.TracesPruned, _ = strconv.Atoi(traceRows[0][0])
	}
	if !opts.DryRun && rep.TracesPruned > 0 {
		_, _ = s.DB.Exec(`DELETE FROM context_traces WHERE repo_id=? AND id NOT IN (SELECT id FROM context_traces WHERE repo_id=? ORDER BY id DESC LIMIT ?)`, opts.RepoID, opts.RepoID, maxTraces)
	}

	// 3. Events pruning: events older than EventTTL
	if opts.EventTTL <= 0 {
		opts.EventTTL = 30 * 24 * time.Hour
	}
	eventCutoff := time.Now().UTC().Add(-opts.EventTTL).Format(time.RFC3339Nano)
	eventRows, err := s.DB.Query(`SELECT COUNT(*) FROM events WHERE repo_id=? AND created_at < ?`, opts.RepoID, eventCutoff)
	if err == nil && len(eventRows) > 0 {
		rep.EventsPruned, _ = strconv.Atoi(eventRows[0][0])
	}
	if !opts.DryRun && rep.EventsPruned > 0 {
		_, _ = s.DB.Exec(`DELETE FROM events WHERE repo_id=? AND created_at < ?`, opts.RepoID, eventCutoff)
	}

	// 4. Stale memories pruning (only if opted in)
	if opts.PruneStaleMemories {
		if opts.StaleTTL <= 0 {
			opts.StaleTTL = 60 * 24 * time.Hour
		}
		staleCutoff := time.Now().UTC().Add(-opts.StaleTTL).Format(time.RFC3339Nano)
		memRows, err := s.DB.Query(`SELECT COUNT(*) FROM memories WHERE repo_id=? AND invalidated_at_revision IS NOT NULL AND reuse_count=0 AND updated_at < ?`, opts.RepoID, staleCutoff)
		if err == nil && len(memRows) > 0 {
			rep.MemoriesPruned, _ = strconv.Atoi(memRows[0][0])
		}
		if !opts.DryRun && rep.MemoriesPruned > 0 {
			_, _ = s.DB.Exec(`DELETE FROM memory_fts WHERE memory_id IN (SELECT id FROM memories WHERE repo_id=? AND invalidated_at_revision IS NOT NULL AND reuse_count=0 AND updated_at < ?)`, opts.RepoID, staleCutoff)
			_, _ = s.DB.Exec(`DELETE FROM evidence WHERE memory_id IN (SELECT id FROM memories WHERE repo_id=? AND invalidated_at_revision IS NOT NULL AND reuse_count=0 AND updated_at < ?)`, opts.RepoID, staleCutoff)
			_, _ = s.DB.Exec(`DELETE FROM claims WHERE memory_id IN (SELECT id FROM memories WHERE repo_id=? AND invalidated_at_revision IS NOT NULL AND reuse_count=0 AND updated_at < ?)`, opts.RepoID, staleCutoff)
			_, _ = s.DB.Exec(`DELETE FROM memories WHERE repo_id=? AND invalidated_at_revision IS NOT NULL AND reuse_count=0 AND updated_at < ?`, opts.RepoID, staleCutoff)
		}
	}

	// Reclaim free pages if not dry run
	if !opts.DryRun && (rep.CacheEntriesPruned > 0 || rep.TracesPruned > 0 || rep.EventsPruned > 0 || rep.MemoriesPruned > 0) {
		_, _ = s.DB.Exec(`PRAGMA incremental_vacuum`)
	}

	return rep, nil
}

func isStoreStopWord(w string) bool {
	switch strings.ToLower(w) {
	case "where", "what", "which", "when", "why", "how", "the", "for", "with", "this", "that", "from", "into", "does", "done", "about", "is", "are", "was", "were", "in", "on", "at", "by", "an", "a", "find", "show", "tell", "logic", "code", "file", "project", "thing", "things":
		return true
	default:
		return false
	}
}

