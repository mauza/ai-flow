package main

import (
	"flag"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadConfigUsesPackagedCatalog(t *testing.T) {
	canonical, err := os.ReadFile("../../deploy/config/catalog.yaml")
	if err != nil {
		t.Fatal(err)
	}
	// A site's catalog need not use the release's upstreams or MCP servers.
	path := filepath.Join(t.TempDir(), "site.yaml")
	const site = "kind: Catalog\npresets: {site: {prompt: site prompt}}\n"
	if err := os.WriteFile(path, []byte(site), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(flag.NewFlagSet("test", flag.ContinueOnError), []string{"-config", path})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.EmbeddedCatalogYAML() != string(canonical) {
		t.Fatal("release input differs from the canonical catalog")
	}
	if p := cfg.Catalog.Presets["site"]; p == nil || p.Prompt != "site prompt" || len(cfg.Catalog.Presets) != 1 {
		t.Fatal("packaged entries must not change the deployment catalog during load")
	}
	doc, _ := cfg.Docs()
	if string(doc) != "\n"+site {
		t.Fatal("deployment document unexpectedly includes release entries")
	}
}
