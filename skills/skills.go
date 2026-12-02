// Package skills embeds the cross-harness Agent Skills this repository
// publishes for the skills CLI, so the binary knows the text it ships:
// `brigada instructions diff brigada-operator` compares an installed
// copy with it. Brigada never installs, updates or removes a copy.
package skills

import _ "embed"

// Operator is skills/brigada-operator/SKILL.md as this binary ships it.
//
//go:embed brigada-operator/SKILL.md
var Operator string
