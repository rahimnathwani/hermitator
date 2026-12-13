package sandbox

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestPiModels(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "universal-20261212", "rootfs", piCatalogDirs[0])
	if err := os.MkdirAll(data, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(data, "opencode-go.json"), []byte(`{
		"anthropic-messages": {"chat:claude-haiku-5-5": {"id": "claude-haiku-5-5"}},
		"openai-completions": {"chat:kimi-k3": {"id": "kimi-k3"}, "chat:glm-5.4": {"id": "glm-5.4"}},
		"typesafe-system-one": {"classifier:jev-1.14": {"id": "jev-1.14"}}}`), 0o644)
	im := &Images{Dir: dir}
	if got := im.PiModels("universal-20261212", "opencode-go"); !slices.Equal(got, []string{"claude-haiku-5-5", "glm-5.4", "kimi-k3"}) {
		t.Fatalf("models = %q", got)
	}
	// Kept: an exported image does not change.
	os.Remove(filepath.Join(data, "opencode-go.json"))
	if got := im.PiModels("universal-20261212", "opencode-go"); len(got) != 3 {
		t.Fatalf("not kept: %q", got)
	}
	for _, c := range []struct{ image, provider string }{
		{"universal-20261212", "deepseek"}, {"universal-20990101", "opencode-go"}, {"../x", "opencode-go"}, {"universal-20261212", "../../etc/passwd"},
	} {
		if got := im.PiModels(c.image, c.provider); got != nil {
			t.Errorf("%s %s = %q", c.image, c.provider, got)
		}
	}
}
