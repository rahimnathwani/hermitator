package sandbox

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// piCatalogDirs are where pi's built-in model lists sit in an image's
// rootfs, one JSON file per provider. npm nests pi-ai under the coding
// agent or hoists it beside it.
var piCatalogDirs = []string{
	"usr/lib/node_modules/@earendil-works/pi-coding-agent/node_modules/@earendil-works/pi-ai/dist/providers/data",
	"usr/lib/node_modules/@earendil-works/pi-ai/dist/providers/data",
}

var piProviderRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

type piCatalogs struct {
	mu    sync.Mutex
	known map[string][]string // by image and provider
}

// PiModels lists, sorted, the chat models pi in an image knows for one
// of its built-in providers, or nil when they cannot be read: an older
// pi laid its catalogue out differently. An exported image never
// changes, so each answer is kept.
func (im *Images) PiModels(image, provider string) []string {
	if !piProviderRE.MatchString(provider) {
		return nil
	}
	key := image + "\x00" + provider
	im.catalogs.mu.Lock()
	defer im.catalogs.mu.Unlock()
	if ids, ok := im.catalogs.known[key]; ok {
		return ids
	}
	img, err := im.Resolve(image)
	if err != nil {
		return nil // not kept: the image may be exported later
	}
	ids := readPiCatalog(img.Rootfs, provider)
	if im.catalogs.known == nil {
		im.catalogs.known = map[string][]string{}
	}
	im.catalogs.known[key] = ids
	return ids
}

// readPiCatalog reads pi-ai's catalogue file for provider. It holds a map
// per API of entries keyed "chat:ID", "image:ID" or "classifier:ID";
// only chat models can run a turn.
func readPiCatalog(rootfs, provider string) []string {
	for _, dir := range piCatalogDirs {
		b, err := os.ReadFile(filepath.Join(rootfs, dir, provider+".json"))
		if err != nil {
			continue
		}
		var byAPI map[string]map[string]struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(b, &byAPI) != nil {
			return nil
		}
		var ids []string
		for _, models := range byAPI {
			for key, m := range models {
				if strings.HasPrefix(key, "chat:") && m.ID != "" && !slices.Contains(ids, m.ID) {
					ids = append(ids, m.ID)
				}
			}
		}
		slices.Sort(ids)
		return ids
	}
	return nil
}
