package guestfiles_test

import (
	"io/fs"
	"path"
	"regexp"
	"testing"

	"github.com/rahimnathwani/hermitator/internal/guestfiles"
	"github.com/rahimnathwani/hermitator/internal/harness"
)

// Every extension the harness loads is in the bundle, with each file its
// code imports by relative path: the vendoring script names them one by
// one, so a new file upstream would otherwise go missing.
func TestExtensionsAreComplete(t *testing.T) {
	imports := regexp.MustCompile(`from "(\./[^"]+)"`)
	for provider, entry := range harness.HostProviders {
		dir := path.Dir(entry)
		if _, err := fs.Stat(guestfiles.FS, entry); err != nil {
			t.Errorf("%s: %v", provider, err)
			continue
		}
		for _, name := range []string{"LICENSE", "SOURCE"} {
			if _, err := fs.Stat(guestfiles.FS, path.Join(dir, name)); err != nil {
				t.Errorf("%s: %v", provider, err)
			}
		}
		ts, _ := fs.Glob(guestfiles.FS, path.Join(dir, "*.ts"))
		for _, f := range ts {
			b, _ := fs.ReadFile(guestfiles.FS, f)
			for _, m := range imports.FindAllStringSubmatch(string(b), -1) {
				want := path.Join(dir, m[1])
				if path.Ext(want) == "" {
					want += ".ts"
				}
				if _, err := fs.Stat(guestfiles.FS, want); err != nil {
					t.Errorf("%s imports %s, which is not in the bundle", f, m[1])
				}
			}
		}
	}
}
