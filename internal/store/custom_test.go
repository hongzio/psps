package store

import (
	"errors"
	"path/filepath"
	"testing"
)

// A source is kept once for a source and ref: keeping it again changes
// only the git env that reads it.
func TestASourceIsKeptOncePerRef(t *testing.T) {
	s := open(t)
	a, err := s.PutCustomSource(CustomSource{Source: "acme/ops", Ref: "main", GitEnv: "work"})
	if err != nil || a.ID == 0 || a.AddedAt.IsZero() {
		t.Fatalf("kept %+v, %v", a, err)
	}
	again, err := s.PutCustomSource(CustomSource{Source: "acme/ops", Ref: "main", GitEnv: "other"})
	if err != nil || again.ID != a.ID || again.GitEnv != "other" || !again.AddedAt.Equal(a.AddedAt) {
		t.Fatalf("kept again %+v, %v", again, err)
	}
	b, _ := s.PutCustomSource(CustomSource{Source: "acme/ops", Ref: "v2"})
	c, _ := s.PutCustomSource(CustomSource{Source: "/Users/me/services"})
	all, err := s.CustomSources()
	if err != nil || len(all) != 3 || all[0].ID != a.ID || all[1].ID != b.ID || all[2].ID != c.ID || all[2].Ref != "" {
		t.Fatalf("sources %+v, %v", all, err)
	}
	if err := s.DeleteCustomSource(b.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteCustomSource(b.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted twice: %v", err)
	}
	if all, _ := s.CustomSources(); len(all) != 2 {
		t.Fatalf("after delete: %+v", all)
	}
}

// The repositories services were installed from before sources were kept
// become sources once; one forgotten after is not kept again.
func TestInstalledRepositoriesBecomeSourcesOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "psps.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, origin := range map[string]string{
		"kisapi": `{"repo":"acme/svc","ref":"main","sub":"kisapi","git_env":"work"}`,
		"deploy": `{"repo":"acme/svc","ref":"main","sub":"deploy","git_env":"work"}`,
		"logs":   `{"path":"/Users/me/services/logs"}`,
	} {
		if err := s.PutCustomService(CustomService{Name: name, Origin: []byte(origin)}); err != nil {
			t.Fatal(err)
		}
	}
	// As a store from before sources: not seeded yet.
	if _, err := s.db.Exec(`DELETE FROM meta WHERE key = ?`, customSourcesSeeded); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	all, err := s.CustomSources()
	if err != nil || len(all) != 1 || all[0].Source != "acme/svc" || all[0].Ref != "main" || all[0].GitEnv != "work" {
		t.Fatalf("seeded %+v, %v", all, err)
	}
	if err := s.DeleteCustomSource(all[0].ID); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if all, _ := s.CustomSources(); len(all) != 0 {
		t.Fatalf("seeded again: %+v", all)
	}
}
