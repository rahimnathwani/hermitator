package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// The list Coral Bricks serves without a key names models
// "coralbricks/ID"; pi knows them as ID. Only chat models with sane IDs
// are kept, and nothing at all is an error rather than an empty menu.
func TestFetchCoralBricksModels(t *testing.T) {
	body := `{"data":[
		{"id":"coralbricks/glm-5.4-value","type":"chat"},
		{"id":"coralbricks/deepseek-v4.1-flash","type":"chat"},
		{"id":"coralbricks/deepseek-v4.1-flash","type":"chat"},
		{"id":"coralbricks/embed-1","type":"embedding"},
		{"id":"coralbricks/--model x","type":"chat"},
		{"id":"qwen4-35b-a3b"}
	]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.Write([]byte(body))
		case "/empty":
			w.Write([]byte(`{"data":[]}`))
		default:
			http.Error(w, "down", http.StatusBadGateway)
		}
	}))
	defer srv.Close()
	ctx := context.Background()
	ids, err := FetchCoralBricksModels(ctx, srv.Client(), srv.URL+"/ok")
	if err != nil || strings.Join(ids, " ") != "deepseek-v4.1-flash glm-5.4-value qwen4-35b-a3b" {
		t.Fatalf("ids = %q, %v", ids, err)
	}
	for _, path := range []string{"/empty", "/down"} {
		if _, err := FetchCoralBricksModels(ctx, srv.Client(), srv.URL+path); err == nil {
			t.Errorf("%s: no error", path)
		}
	}
}

// /model offers what Coral Bricks lists now, the shortcuts first.
func TestCoralBricksChoicesFollowTheLiveList(t *testing.T) {
	defer setCoralBricksModels(nil)
	live := append(CoralBricksModels(), "glm-5.4-value", "glm-5.4-abliterated-value")
	setCoralBricksModels(live)
	suggested, all := PiChoices(ProviderCoralBricks, nil, nil)
	if !slices.Equal(suggested, PiModels[ProviderCoralBricks]) || len(all) != len(live) || !slices.Contains(all, "glm-5.4-value") {
		t.Fatalf("suggested %q, all %q", suggested, all)
	}
	if !KnownModel("pi", all, "glm-5.4-value") {
		t.Fatal("a live model is not known")
	}
}
