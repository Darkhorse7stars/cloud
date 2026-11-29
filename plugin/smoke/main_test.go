package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProbesAreUniqueAndExistInPrivateSpec(t *testing.T) {
	specPath := filepath.Join("..", "..", "private.yaml")
	raw, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatalf("read %s: %v", specPath, err)
	}
	spec := string(raw)

	seenNames := map[string]string{}
	seenPaths := map[string]string{}
	for _, p := range probes {
		if prev, ok := seenNames[p.name]; ok {
			t.Errorf("duplicate probe name %q (%s and %s)", p.name, prev, p.path)
		}
		seenNames[p.name] = p.path
		if prev, ok := seenPaths[p.path]; ok {
			t.Errorf("duplicate probe path %q (%s and %s)", p.path, prev, p.name)
		}
		seenPaths[p.path] = p.name

		routePath, _, _ := strings.Cut(p.path, "?")
		if routePath == "/readyz" || strings.HasSuffix(routePath, "/health") {
			continue
		}
		if !strings.Contains(spec, "  "+routePath+":\n") {
			t.Errorf("probe %q targets %q, which is not a registered path in private.yaml", p.name, routePath)
		}
	}
}

func TestEvaluate(t *testing.T) {
	pub := probe{name: "models", method: http.MethodGet, path: "/v1/models", class: classPublic}
	auth := probe{name: "router-stats", method: http.MethodGet, path: "/v1/ai/router/stats", class: classAuthed}

	if ok, _ := evaluate(pub, http.StatusOK, false, false); !ok {
		t.Error("public 200 without token must pass")
	}
	if ok, _ := evaluate(pub, http.StatusPaymentRequired, false, false); ok {
		t.Error("402 on read must always fail")
	}
	if ok, _ := evaluate(auth, http.StatusUnauthorized, false, false); !ok {
		t.Error("authed 401 without token must pass")
	}
	if ok, _ := evaluate(auth, http.StatusNotFound, false, false); ok {
		t.Error("authed 404 must fail")
	}
	if ok, _ := evaluate(auth, http.StatusUnauthorized, true, true); ok {
		t.Error("authed 401 with token in strict mode must fail")
	}
	if ok, _ := evaluate(auth, http.StatusOK, true, true); !ok {
		t.Error("authed 200 with token in strict mode must pass")
	}
}
