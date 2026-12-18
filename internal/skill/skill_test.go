package skill_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arran4/records/internal/skill"
	"github.com/arran4/records/skills"
)

func mustCanonicalFiles(t *testing.T) ([]byte, []byte) {
	t.Helper()
	skillMD, err := os.ReadFile(filepath.Join("..", "..", "skills", "records", "SKILL.md"))
	if err != nil {
		t.Fatalf("read canonical SKILL.md: %v", err)
	}
	refMD, err := os.ReadFile(filepath.Join("..", "..", "skills", "records", "references", "mcp-workflow.md"))
	if err != nil {
		t.Fatalf("read canonical reference: %v", err)
	}
	return skillMD, refMD
}

func TestCanonicalSkillValidityAndExportStdout(t *testing.T) {
	skillMD, _ := mustCanonicalFiles(t)
	s := string(skillMD)
	if !strings.HasPrefix(s, "---\nname: records\n") {
		t.Fatalf("SKILL.md missing Agent Skills frontmatter:\n%s", s)
	}
	if !bytes.Equal(skills.RecordsSkillMD, skillMD) {
		t.Fatal("embedded RecordsSkillMD differs from canonical skills/records/SKILL.md")
	}

	var buf bytes.Buffer
	if err := skill.ExportStdout(&buf); err != nil {
		t.Fatalf("ExportStdout: %v", err)
	}
	if !bytes.Equal(buf.Bytes(), skillMD) {
		t.Fatal("ExportStdout did not match canonical SKILL.md")
	}
}

func TestExportDirPreservesLayoutAndRefusesOverwrite(t *testing.T) {
	skillMD, refMD := mustCanonicalFiles(t)
	outDir := t.TempDir()

	dest, err := skill.ExportDir(outDir)
	if err != nil {
		t.Fatalf("ExportDir: %v", err)
	}
	if dest != filepath.Join(outDir, "records") {
		t.Fatalf("unexpected export dest %q", dest)
	}
	gotSkill, err := os.ReadFile(filepath.Join(dest, "SKILL.md"))
	if err != nil || !bytes.Equal(gotSkill, skillMD) {
		t.Fatalf("exported SKILL.md mismatch: err=%v", err)
	}
	gotRef, err := os.ReadFile(filepath.Join(dest, "references", "mcp-workflow.md"))
	if err != nil || !bytes.Equal(gotRef, refMD) {
		t.Fatalf("exported references/mcp-workflow.md mismatch: err=%v", err)
	}

	if _, err := skill.ExportDir(outDir); err == nil {
		t.Fatal("expected second ExportDir to refuse overwriting existing directory")
	}
}

func TestInstallValidationScopesAndNoSideEffects(t *testing.T) {
	skillMD, _ := mustCanonicalFiles(t)
	projDir := t.TempDir()
	homeDir := t.TempDir()
	getwd := func() (string, error) { return projDir, nil }
	gethome := func() (string, error) { return homeDir, nil }

	// Invalid scope / agent must fail BEFORE writing anything to projDir or homeDir.
	if _, err := skill.Install("global", "common", getwd, gethome); err == nil {
		t.Fatal("expected invalid scope error")
	}
	if _, err := skill.Install("project", "unknown-agent", getwd, gethome); err == nil {
		t.Fatal("expected invalid agent error")
	}
	entriesProj, _ := os.ReadDir(projDir)
	entriesHome, _ := os.ReadDir(homeDir)
	if len(entriesProj) != 0 || len(entriesHome) != 0 {
		t.Fatalf("invalid install touched disk: proj=%v home=%v", entriesProj, entriesHome)
	}

	// Default project + common installs under <projDir>/.agents/skills/records.
	p1, err := skill.Install("", "", getwd, gethome)
	if err != nil {
		t.Fatalf("default Install: %v", err)
	}
	wantDefault := filepath.Join(projDir, ".agents", "skills", "records")
	if p1 != wantDefault {
		t.Fatalf("got default path %q, want %q", p1, wantDefault)
	}
	b, err := os.ReadFile(filepath.Join(p1, "SKILL.md"))
	if err != nil || !bytes.Equal(b, skillMD) {
		t.Fatalf("installed SKILL.md mismatch: err=%v", err)
	}
	// Existing directory is refused cleanly.
	if _, err := skill.Install("project", "common", getwd, gethome); err == nil {
		t.Fatal("expected Install to refuse existing destination")
	}

	// User scope Gemini & Antigravity destinations resolve distinctly inside temp home.
	pg, err := skill.Install("user", "gemini", getwd, gethome)
	if err != nil || pg != filepath.Join(homeDir, ".gemini", "skills", "records") {
		t.Fatalf("user gemini path = %q, err=%v", pg, err)
	}
	pa, err := skill.Install("user", "antigravity", getwd, gethome)
	if err != nil || pa != filepath.Join(homeDir, ".gemini", "antigravity-cli", "skills", "records") {
		t.Fatalf("user antigravity path = %q, err=%v", pa, err)
	}
}
