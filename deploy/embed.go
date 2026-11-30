// Package deploy embeds the repository's catalog so a release ships its
// presets, templates and skills with the binary.
package deploy

import _ "embed"

// Catalog is config/catalog.yaml: applied at startup as the base layer under
// the deployment's config files (see internal/app/config.go). It must stand
// alone: no prompt_file or skill path.
//
//go:embed config/catalog.yaml
var Catalog []byte
