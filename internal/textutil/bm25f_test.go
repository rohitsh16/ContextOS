package textutil

import (
	"reflect"
	"testing"
)

func TestSplitIdentifier(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"GetOrCreateRepo", []string{"get", "or", "create", "repo"}},
		{"HTTPServer", []string{"http", "server"}},
		{"valid_from_revision", []string{"valid", "from", "revision"}},
		{"v2Handler", []string{"v", "2", "handler"}},
		{"", nil},
	}
	for _, tc := range cases {
		got := SplitIdentifier(tc.in)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("SplitIdentifier(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestCodeTokensIncludesWholeAndParts(t *testing.T) {
	got := CodeTokens("GetOrCreateRepo")
	wantSet := map[string]bool{"getorcreaterepo": true, "get": true, "or": true, "create": true, "repo": true}
	for _, tok := range got {
		delete(wantSet, tok)
	}
	if len(wantSet) > 0 {
		t.Fatalf("missing tokens %v in %v", wantSet, got)
	}
}

func TestBM25FFieldWeighting(t *testing.T) {
	w := DefaultCodeFieldWeights()
	nameMatch := FieldedDoc{
		Name: "RefreshRepo",
		Path: "internal/server/service.go",
		Body: "unrelated helper code for formatting strings",
	}
	bodyOnlyMatch := FieldedDoc{
		Name: "FormatString",
		Path: "internal/util/fmt.go",
		Body: "calls RefreshRepo once during shutdown logging and formatting extra text here",
	}

	sName := BM25FScore("refresh repo", nameMatch, w)
	sBody := BM25FScore("refresh repo", bodyOnlyMatch, w)
	if sName <= sBody {
		t.Fatalf("expected symbol name match (%.4f) > body-only match (%.4f)", sName, sBody)
	}
	if sName <= 0 || sName > 1 {
		t.Fatalf("expected score in (0, 1], got %.4f", sName)
	}
}
