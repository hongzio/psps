package isolation

import (
	"strings"
	"testing"
)

// The Dockerfile's steps run as docker runs them: a continued line one
// shell command, comments left out, COPY and ENTRYPOINT read.
func TestDockerfileReadsAsDockerReadsIt(t *testing.T) {
	spec, err := parseDockerfile(dockerfile)
	if err != nil {
		t.Fatal(err)
	}
	if spec.From != "docker.io/library/node:22-bookworm-slim" {
		t.Fatalf("from %q", spec.From)
	}
	first := spec.Steps[0].Run
	if strings.Contains(first, "\n") || !strings.Contains(first, "apt-get update  && apt-get install") {
		t.Fatalf("first step %q", first)
	}
	var copied bool
	for _, st := range spec.Steps {
		if st.Copy == "psps-shim" && st.Dest == "/usr/local/bin/psps-shim" {
			copied = true
		}
		if strings.Contains(st.Run, "# ") && strings.HasPrefix(strings.TrimSpace(st.Run), "#") {
			t.Fatalf("a comment ran: %q", st.Run)
		}
	}
	if !copied {
		t.Fatalf("no COPY of the shim: %+v", spec.Steps)
	}
	if len(spec.Entrypoint) == 0 || spec.Entrypoint[0] != "/usr/local/bin/psps-shim" {
		t.Fatalf("entrypoint %q", spec.Entrypoint)
	}
}

func TestRefsReadAsDockerReadsThem(t *testing.T) {
	for in, want := range map[string]imageRef{
		"docker.io/library/node:22-bookworm-slim": {"registry-1.docker.io", "library/node", "22-bookworm-slim"},
		"node:22":          {"registry-1.docker.io", "library/node", "22"},
		"ghcr.io/a/b:c":    {"ghcr.io", "a/b", "c"},
		"localhost:5000/x": {"localhost:5000", "x", "latest"},
	} {
		got, err := parseRef(in)
		if err != nil || got != want {
			t.Errorf("%s: %+v %v", in, got, err)
		}
	}
}
