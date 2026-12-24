// Package sdk holds the source of the Blood `pulumi` package, so that the language host can put it in a program's
// workspace.
package sdk

import "embed"

//go:embed pulumi
var Pulumi embed.FS
