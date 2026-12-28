// Package migrations embeds the ordered schema files in the Wardstone binary.
package migrations

import "embed"

//go:embed *.sql
var Files embed.FS
