// Package releasecatalog embeds the canonical catalog without a generated copy.
package releasecatalog

import _ "embed"

//go:embed catalog.yaml
var catalogYAML string

// YAML returns the catalog shipped with this binary.
func YAML() string { return catalogYAML }
