// Package shelfcrawler holds the v2 index contract shared with the Shelf web app: schema.sql (the table layout) and the
// version it declares. The rules around it (versioning, ids, publishing, the crawler HTTP API) are in docs/contract.md.
package shelfcrawler

import _ "embed"

// SchemaV2 is the v2 index schema (schema.sql). Applying it twice is harmless.
//
//go:embed schema.sql
var SchemaV2 string

// SchemaVersion is the MAJOR.MINOR version schema.sql writes to meta.schema_version.
const SchemaVersion = "2.0"
