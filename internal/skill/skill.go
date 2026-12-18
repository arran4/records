package skill

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/arran4/records/skills"
)

// SkillName is the canonical name of the bundled Records Agent Skill.
const SkillName = "records"

// SupportedScopes lists valid explicit installation scopes.
var SupportedScopes = []string{"project", "user"}

// SupportedAgents lists supported agent target identifiers for offline installation.
var SupportedAgents = []string{"common", "gemini", "antigravity", "codex", "claude"}

// ExportStdout writes the canonical SKILL.md entry document directly to w without touching the filesystem.
func ExportStdout(w io.Writer) error {
	if w == nil {
		return fmt.Errorf("output writer is nil")
	}
	_, err := w.Write(skills.RecordsSkillMD)
	return err
}

// ExportDir writes the complete canonical skill bundle to <outputDir>/records.
// It refuses to overwrite an existing destination directory.
func ExportDir(outputDir string) (string, error) {
	cleanOut := strings.TrimSpace(outputDir)
	if cleanOut == "" {
		return "", fmt.Errorf("output directory cannot be empty")
	}
	absRoot, err := filepath.Abs(cleanOut)
	if err != nil {
		return "", fmt.Errorf("resolve output directory %q: %w", outputDir, err)
	}
	destDir, err := safeChildDir(absRoot, SkillName)
	if err != nil {
		return "", err
	}
	if err := ensureAbsent(destDir); err != nil {
		return "", err
	}
	if err := writeEmbeddedBundle(destDir); err != nil {
		return "", err
	}
	return destDir, nil
}

// ResolveInstallTarget computes the validated create-only install destination without creating files.
func ResolveInstallTarget(scope, agent string, getwd, homeDir func() (string, error)) (string, error) {
	sc := strings.ToLower(strings.TrimSpace(scope))
	if sc == "" {
		sc = "project"
	}
	if !slices.Contains(SupportedScopes, sc) {
		return "", fmt.Errorf("invalid scope %q (supported: %s)", scope, strings.Join(SupportedScopes, ", "))
	}

	ag := strings.ToLower(strings.TrimSpace(agent))
	if ag == "" {
		ag = "common"
	}
	if !slices.Contains(SupportedAgents, ag) {
		return "", fmt.Errorf("invalid agent %q (supported: %s)", agent, strings.Join(SupportedAgents, ", "))
	}

	var skillsBase string
	switch sc {
	case "project":
		if getwd == nil {
			getwd = os.Getwd
		}
		wd, err := getwd()
		if err != nil {
			return "", fmt.Errorf("determine working directory: %w", err)
		}
		absWD, err := filepath.Abs(wd)
		if err != nil {
			return "", fmt.Errorf("resolve working directory: %w", err)
		}
		switch ag {
		case "common":
			skillsBase = filepath.Join(absWD, ".agents", "skills")
		case "gemini", "antigravity":
			skillsBase = filepath.Join(absWD, ".gemini", "skills")
		case "codex":
			skillsBase = filepath.Join(absWD, ".codex", "skills")
		case "claude":
			skillsBase = filepath.Join(absWD, ".claude", "skills")
		}
	case "user":
		if homeDir == nil {
			homeDir = os.UserHomeDir
		}
		home, err := homeDir()
		if err != nil {
			return "", fmt.Errorf("determine user home directory: %w", err)
		}
		absHome, err := filepath.Abs(home)
		if err != nil {
			return "", fmt.Errorf("resolve user home directory: %w", err)
		}
		switch ag {
		case "common":
			skillsBase = filepath.Join(absHome, ".agents", "skills")
		case "gemini":
			skillsBase = filepath.Join(absHome, ".gemini", "skills")
		case "antigravity":
			skillsBase = filepath.Join(absHome, ".gemini", "antigravity-cli", "skills")
		case "codex":
			skillsBase = filepath.Join(absHome, ".codex", "skills")
		case "claude":
			skillsBase = filepath.Join(absHome, ".claude", "skills")
		}
	}

	return safeChildDir(skillsBase, SkillName)
}

// Install installs the canonical bundled skill offline into the resolved scope/agent destination.
// It fails before writing any files if validation fails or the target already exists.
func Install(scope, agent string, getwd, homeDir func() (string, error)) (string, error) {
	destDir, err := ResolveInstallTarget(scope, agent, getwd, homeDir)
	if err != nil {
		return "", err
	}
	if err := ensureAbsent(destDir); err != nil {
		return "", err
	}
	if err := writeEmbeddedBundle(destDir); err != nil {
		return "", err
	}
	return destDir, nil
}

func safeChildDir(parentAbs, childName string) (string, error) {
	joined := filepath.Join(parentAbs, childName)
	rel, err := filepath.Rel(parentAbs, joined)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("resolved skill path %q escapes destination %q", joined, parentAbs)
	}
	return joined, nil
}

func ensureAbsent(destDir string) error {
	if _, err := os.Stat(destDir); err == nil {
		return fmt.Errorf("destination %s already exists (create-only installer refuses to overwrite existing files)", destDir)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("check destination %s: %w", destDir, err)
	}
	return nil
}

func writeEmbeddedBundle(destDir string) error {
	sub, err := fs.Sub(skills.RecordsSkillFS, SkillName)
	if err != nil {
		return fmt.Errorf("open embedded skill bundle: %w", err)
	}
	return fs.WalkDir(sub, ".", func(rel string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		cleanRel := filepath.Clean(filepath.FromSlash(rel))
		if cleanRel == ".." || strings.HasPrefix(cleanRel, ".."+string(os.PathSeparator)) {
			return fmt.Errorf("invalid embedded skill path %q", rel)
		}
		targetPath := destDir
		if cleanRel != "." {
			targetPath = filepath.Join(destDir, cleanRel)
			rCheck, err := filepath.Rel(destDir, targetPath)
			if err != nil || rCheck == ".." || strings.HasPrefix(rCheck, ".."+string(os.PathSeparator)) {
				return fmt.Errorf("embedded path %q escapes destination", rel)
			}
		}
		if d.IsDir() {
			return os.MkdirAll(targetPath, 0o750)
		}
		data, err := fs.ReadFile(sub, rel)
		if err != nil {
			return fmt.Errorf("read embedded file %q: %w", rel, err)
		}
		if err := os.MkdirAll(filepath.Dir(targetPath), 0o750); err != nil {
			return err
		}
		return os.WriteFile(targetPath, data, 0o644)
	})
}
