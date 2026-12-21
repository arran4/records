package web

import (
	"testing"
	"testing/fstest"
)

func TestAssetRegistryRewritesRelativeJSImportsAndPropagatesHashChanges(t *testing.T) {
	fs1 := fstest.MapFS{
		"styles.css": &fstest.MapFile{Data: []byte("body { color: black; }")},
		"api.js":     &fstest.MapFile{Data: []byte("export const x = 1;")},
		"helpers.js": &fstest.MapFile{Data: []byte("export const y = 1;")},
		"app.js":     &fstest.MapFile{Data: []byte("import { x } from './api.js';\nimport { y } from './helpers.js';\nconsole.log(x, y);")},
	}
	reg1, err := newAssetRegistry(fs1)
	if err != nil {
		t.Fatalf("newAssetRegistry fs1: %v", err)
	}
	helpers1, err := reg1.AssetURL("helpers.js")
	if err != nil {
		t.Fatal(err)
	}
	app1, err := reg1.AssetURL("app.js")
	if err != nil {
		t.Fatal(err)
	}
	api1, err := reg1.AssetURL("api.js")
	if err != nil {
		t.Fatal(err)
	}

	fs2 := fstest.MapFS{
		"styles.css": fs1["styles.css"],
		"api.js":     fs1["api.js"],
		"helpers.js": &fstest.MapFile{Data: []byte("export const y = 2;")},
		"app.js":     fs1["app.js"],
	}
	reg2, err := newAssetRegistry(fs2)
	if err != nil {
		t.Fatalf("newAssetRegistry fs2: %v", err)
	}
	helpers2, _ := reg2.AssetURL("helpers.js")
	app2, _ := reg2.AssetURL("app.js")
	api2, _ := reg2.AssetURL("api.js")

	if helpers1 == helpers2 {
		t.Fatalf("helpers.js URL did not change after content edit: %s", helpers1)
	}
	if app1 == app2 {
		t.Fatalf("app.js URL did not change after imported helpers.js changed: %s", app1)
	}
	if api1 != api2 {
		t.Fatalf("unchanged api.js URL changed unexpectedly: %s vs %s", api1, api2)
	}
}

func TestAssetRegistryRejectsMissingAndCyclicImports(t *testing.T) {
	missingFS := fstest.MapFS{
		"app.js": &fstest.MapFile{Data: []byte("import { x } from './missing.js';")},
	}
	if _, err := newAssetRegistry(missingFS); err == nil {
		t.Fatal("expected error for missing relative JS import")
	}

	cycleFS := fstest.MapFS{
		"a.js": &fstest.MapFile{Data: []byte("import './b.js';")},
		"b.js": &fstest.MapFile{Data: []byte("import './a.js';")},
	}
	if _, err := newAssetRegistry(cycleFS); err == nil {
		t.Fatal("expected error for cyclic relative JS imports")
	}
}
