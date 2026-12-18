package skills

import "embed"

// RecordsSkillFS embeds the complete canonical skills/records directory.
//
//go:embed all:records
var RecordsSkillFS embed.FS

// RecordsSkillMD contains the canonical SKILL.md entry document bytes.
//
//go:embed records/SKILL.md
var RecordsSkillMD []byte
