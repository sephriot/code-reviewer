package github

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGetPRDetailsIncludesLineChanges(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/acme/repo/pulls/1" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"number":1,"title":"change","user":{"login":"alice"},"head":{"sha":"abc"},"state":"open","additions":24,"deletions":7}`))
	}))
	defer srv.Close()

	client := testClient(t, srv, "alice")
	pr, err := client.GetPRDetails(context.Background(), "acme", "repo", 1)
	if err != nil {
		t.Fatal(err)
	}
	if pr.Additions == nil || *pr.Additions != 24 || pr.Deletions == nil || *pr.Deletions != 7 {
		t.Fatalf("line changes = %#v", pr)
	}
}

func TestGetFileContentRejectsMissingSnippetTargets(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/repos/acme/repo/contents/dir" {
			_, _ = w.Write([]byte("[]"))
			return
		}
		_, _ = w.Write([]byte(`{"encoding":"base64","content":"YQo="}`))
	}))
	defer srv.Close()
	client := testClient(t, srv, "alice")
	for path, line := range map[string]int{"file": 99, "dir": 1, "trailing-newline": 2} {
		t.Run(path, func(t *testing.T) {
			if _, _, err := client.GetFileContent(context.Background(), "acme", "repo", "abc", path, line, 5); err == nil {
				t.Fatal("expected unavailable snippet")
			}
		})
	}
}
