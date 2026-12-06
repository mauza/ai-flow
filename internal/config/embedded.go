package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"

	yamlv3 "go.yaml.in/yaml/v3"
	"sigs.k8s.io/yaml"
)

// LoadWithEmbeddedCatalog validates the release input before loading any
// deployment files. The two inputs stay separate until reconciliation;
// references into the catalog are checked against the final documents.
func LoadWithEmbeddedCatalog(release string, paths ...string) (*Config, error) {
	if err := ValidateEmbeddedCatalog(release); err != nil {
		return nil, fmt.Errorf("embedded catalog: %w", err)
	}
	return load(release, paths...)
}

// EmbeddedCatalogYAML returns the validated release document, or an empty
// string for configs loaded without an embedded catalog.
func (c *Config) EmbeddedCatalogYAML() string { return c.embeddedCatalogDoc }

// ValidateEmbeddedCatalog also checks persisted release baselines, without
// tying their validity to the current deployment's environment.
func ValidateEmbeddedCatalog(doc string) error {
	// YAMLToJSONStrict only reads the first document. Reject trailing
	// documents before decoding the catalog.
	dec := yamlv3.NewDecoder(strings.NewReader(doc))
	var node yamlv3.Node
	if err := dec.Decode(&node); err != nil {
		if err == io.EOF {
			return fmt.Errorf("expected one Catalog document")
		}
		return err
	}
	if err := dec.Decode(&node); err != io.EOF {
		if err != nil {
			return err
		}
		return fmt.Errorf("expected one Catalog document")
	}
	raw, err := yaml.YAMLToJSONStrict([]byte(doc))
	if err != nil {
		return err
	}
	// Decode into the catalog schema without coercing YAML scalars to strings.
	var cat Catalog
	jd := json.NewDecoder(bytes.NewReader(raw))
	jd.DisallowUnknownFields()
	if err := jd.Decode(&cat); err != nil {
		return err
	}
	if cat.Kind != "Catalog" {
		return fmt.Errorf("expected kind Catalog, got %q", cat.Kind)
	}

	// The release catalog must not depend on files in the working directory
	// or on any particular deployment's upstreams or MCP servers.
	errs := cat.validationErrors()
	for name, p := range cat.Presets {
		if p != nil && p.PromptFile != "" {
			errs = append(errs, fmt.Sprintf("preset %s: prompt_file is not supported in the embedded catalog", name))
		}
	}
	for name, s := range cat.Skills {
		if s != nil && s.Path != "" {
			errs = append(errs, fmt.Sprintf("skill %s: path is not supported in the embedded catalog", name))
		}
	}
	if len(errs) != 0 {
		sort.Strings(errs)
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}
