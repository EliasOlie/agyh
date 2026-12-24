package bridge

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EliasOlie/agyh/internal/config"
)

// A hub that hands out an upload address on a second server.
func newFileHub(t *testing.T, storageStatus int) (filesFixture, map[string]string) {
	t.Helper()
	f := newFilesBridge(t)
	stored := map[string]string{}
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("the hub token reached the storage")
		}
		body, _ := io.ReadAll(r.Body)
		stored[r.Method+" "+r.URL.Path+" "+r.Header.Get("Content-Type")] = string(body)
		w.WriteHeader(storageStatus)
	}))
	t.Cleanup(storage.Close)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Name string
			Size int64
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if r.URL.Path != "/agyh/tasks/aaaaaa/files" || in.Size == 0 {
			t.Errorf("asked %s %+v", r.URL.Path, in)
		}
		writeJSON(w, http.StatusOK, map[string]string{"file_id": "aaaaaa-1/" + in.Name, "url": storage.URL + "/put/" + in.Name + "?X-Amz-Signature=s3cret"})
	}))
	t.Cleanup(hub.Close)
	f.b.cfg.Hub = config.Hub{URL: hub.URL, Token: "hub-token"}
	link, err := newHubLink(f.b)
	if err != nil {
		t.Fatal(err)
	}
	f.b.hubTasks["aaaaaa"] = &hubTask{running: true, link: link}
	return f, stored
}

func TestHubTaskFileReachesPhoneAndHub(t *testing.T) {
	f, stored := newFileHub(t, http.StatusOK)
	putFile(t, filepath.Join(f.ws, "proposta.pdf"), "%PDF-1.7")
	putFile(t, filepath.Join(f.ws, ".env"), "TOKEN=x")
	res := f.b.SendFiles(t.Context(), FileRequest{Paths: []string{"proposta.pdf", ".env"}, Cwd: f.ws, HubTask: "aaaaaa"})
	if strings.Join(res[0].Sent, ",") != "telegram,hub" || res[0].Error != "" || res[1].Error == "" {
		t.Fatalf("results = %+v", res)
	}
	if len(stored) != 1 || stored["PUT /put/proposta.pdf application/pdf"] != "%PDF-1.7" {
		t.Fatalf("stored = %v", stored)
	}
	files, notes := f.b.endHubTask("aaaaaa", "")
	if len(files) != 1 || files[0] != (hubFile{"aaaaaa-1/proposta.pdf", "proposta.pdf", 8}) || len(notes) != 0 {
		t.Fatalf("files = %+v, notes = %v", files, notes)
	}

	// After the task, or outside one, only the phone gets it.
	for _, id := range []string{"aaaaaa", "ffffff", ""} {
		res = f.b.SendFiles(t.Context(), FileRequest{Paths: []string{"proposta.pdf"}, Cwd: f.ws, HubTask: id})
		if strings.Join(res[0].Sent, ",") != "telegram" {
			t.Fatalf("task %q: %+v", id, res[0])
		}
	}
}

func TestHubTaskFileFailureIsReported(t *testing.T) {
	f, _ := newFileHub(t, http.StatusForbidden)
	putFile(t, filepath.Join(f.ws, "a.pdf"), "%PDF-1.7")
	res := f.b.SendFiles(t.Context(), FileRequest{Paths: []string{"a.pdf"}, Cwd: f.ws, HubTask: "aaaaaa"})
	if strings.Join(res[0].Sent, ",") != "telegram" || res[0].Error != "" {
		t.Fatalf("result = %+v", res[0])
	}
	files, notes := f.b.endHubTask("aaaaaa", "")
	if len(files) != 0 || len(notes) != 1 || !strings.Contains(notes[0], "a.pdf") || strings.Contains(notes[0], "s3cret") {
		t.Fatalf("files = %v, notes = %v", files, notes)
	}
}
