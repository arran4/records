package web

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"
)

//go:embed static/*
var embeddedAssetsFS embed.FS

var (
	jsRelImportRe = regexp.MustCompile(`(['"])\.\/([A-Za-z0-9_./-]+\.js)(['"])`)
	defaultAssets = mustBuildEmbeddedAssets()
)

type embeddedAsset struct {
	LogicalName string
	Bytes       []byte
	ETag        string
}

type assetRegistry struct {
	logicalToURL map[string]string
	urlToAsset   map[string]*embeddedAsset
}

func mustBuildEmbeddedAssets() *assetRegistry {
	sub, err := fs.Sub(embeddedAssetsFS, "static")
	if err != nil {
		panic(err)
	}
	reg, err := newAssetRegistry(sub)
	if err != nil {
		panic(err)
	}
	return reg
}

func newAssetRegistry(fsys fs.FS) (*assetRegistry, error) {
	rawFiles := make(map[string][]byte)
	var names []string
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if strings.HasSuffix(p, ".test.mjs") {
			return nil
		}
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			return fmt.Errorf("read asset %s: %w", p, err)
		}
		rawFiles[p] = b
		names = append(names, p)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(names)

	reg := &assetRegistry{
		logicalToURL: make(map[string]string, len(names)),
		urlToAsset:   make(map[string]*embeddedAsset, len(names)),
	}
	pending := make(map[string][]byte, len(names))
	for _, name := range names {
		if strings.HasSuffix(name, ".js") && jsRelImportRe.Match(rawFiles[name]) {
			pending[name] = rawFiles[name]
			continue
		}
		reg.add(name, rawFiles[name])
	}

	// Iteratively rewrite JS modules whose relative imports are already hashed.
	for len(pending) > 0 {
		progressed := false
		pendingNames := make([]string, 0, len(pending))
		for name := range pending {
			pendingNames = append(pendingNames, name)
		}
		sort.Strings(pendingNames)
		for _, name := range pendingNames {
			src := pending[name]
			dir := path.Dir(name)
			matches := jsRelImportRe.FindAllSubmatch(src, -1)
			ready := true
			for _, m := range matches {
				target := path.Clean(path.Join(dir, string(m[2])))
				if _, ok := reg.logicalToURL[target]; !ok {
					if _, exists := rawFiles[target]; !exists {
						return nil, fmt.Errorf("asset %s imports missing relative module %s", name, target)
					}
					ready = false
					break
				}
			}
			if !ready {
				continue
			}
			rewritten := jsRelImportRe.ReplaceAllFunc(src, func(tok []byte) []byte {
				m := jsRelImportRe.FindSubmatch(tok)
				quote := string(m[1])
				target := path.Clean(path.Join(dir, string(m[2])))
				return []byte(quote + reg.logicalToURL[target] + string(m[3]))
			})
			if jsRelImportRe.Match(rewritten) {
				return nil, fmt.Errorf("asset %s retained unresolved relative JS import", name)
			}
			reg.add(name, rewritten)
			delete(pending, name)
			progressed = true
		}
		if !progressed {
			return nil, fmt.Errorf("cyclic relative JS imports among %v", pendingNames)
		}
	}

	return reg, nil
}

func (r *assetRegistry) add(logicalName string, content []byte) {
	sum := sha256.Sum256(content)
	digest := hex.EncodeToString(sum[:])
	ext := path.Ext(logicalName)
	base := strings.TrimSuffix(logicalName, ext)
	urlPath := fmt.Sprintf("/assets/%s.%s%s", base, digest, ext)
	r.logicalToURL[logicalName] = urlPath
	r.urlToAsset[urlPath] = &embeddedAsset{
		LogicalName: logicalName,
		Bytes:       content,
		ETag:        fmt.Sprintf(`"%s"`, digest),
	}
}

func (r *assetRegistry) AssetURL(logicalName string) (string, error) {
	if u, ok := r.logicalToURL[logicalName]; ok {
		return u, nil
	}
	return "", fmt.Errorf("asset not found: %s", logicalName)
}

func (r *assetRegistry) GetAsset(urlPath string) (*embeddedAsset, bool) {
	a, ok := r.urlToAsset[urlPath]
	return a, ok
}

func (r *assetRegistry) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	asset, ok := r.GetAsset(req.URL.Path)
	if !ok {
		http.NotFound(w, req)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("ETag", asset.ETag)
	http.ServeContent(w, req, asset.LogicalName, time.Time{}, bytes.NewReader(asset.Bytes))
}
