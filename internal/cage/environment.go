package cage

import (
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/Lee-xeo/Claude-Cage/internal/paths"
	"github.com/Lee-xeo/Claude-Cage/internal/vmname"
)

type EnvironmentRecord struct {
	Directory         string `json:"directory"`
	IdentityDirectory string `json:"identity_directory,omitempty"`
}

const projectEnvironmentsDir = "p"

var projectIDEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

func projectPathID(path string) string {
	digest := sha256.Sum256([]byte(filepath.Clean(path)))
	return projectIDEncoding.EncodeToString(digest[:8])
}

// ProjectEnvironmentProfile uses short components so the platform can create
// Lima's Unix sockets. The controller also verifies the full bound path.
func ProjectEnvironmentProfile(base, root string) string {
	return filepath.Join(base, projectEnvironmentsDir, projectPathID(root))
}

// A named layout lets a controller fail closed even if its binding record
// is missing, without treating an ordinary custom profile as project-bound.
func IsProjectEnvironment(profile string) bool {
	name := filepath.Base(profile)
	if filepath.Base(filepath.Dir(profile)) != projectEnvironmentsDir || len(name) != projectIDEncoding.EncodedLen(8) {
		return false
	}
	_, err := projectIDEncoding.DecodeString(strings.ToLower(name))
	return err == nil
}

func LoadEnvironmentRecord(profile string) (EnvironmentRecord, error) {
	var saved EnvironmentRecord
	data, err := os.ReadFile(filepath.Join(profile, "environment.json"))
	if errors.Is(err, os.ErrNotExist) {
		return saved, nil
	}
	if err != nil {
		return saved, err
	}
	if json.Unmarshal(data, &saved) != nil || !filepath.IsAbs(saved.Directory) ||
		saved.IdentityDirectory != "" && !filepath.IsAbs(saved.IdentityDirectory) {
		return saved, errors.New("环境工作目录记录无效，请保留原配置并导出诊断记录")
	}
	return saved, nil
}

// DefaultEnvironmentDir keeps download transfers outside the default profile,
// including independent profiles stored below that profile's directory.
func DefaultEnvironmentDir(profile string) string {
	path := filepath.Clean(profile) + "-downloads"
	if home, err := os.UserHomeDir(); err == nil {
		defaultProfile := filepath.Join(home, ".claude-cage")
		if !paths.Equal(profile, defaultProfile) && StorageContains(defaultProfile, profile) {
			if IsProjectEnvironment(profile) {
				// The default VM mounts its entire downloads directory. Dedicated
				// guests below this profile need a separate tree outside it.
				path = filepath.Join(defaultProfile+"-project-downloads", projectPathID(profile))
			} else if relative, err := filepath.Rel(defaultProfile, profile); err == nil {
				path = filepath.Join(defaultProfile+"-downloads", relative)
			}
		}
	}
	if IsProjectEnvironment(profile) {
		// Preserve the unique leaf name. Following a replacement link here
		// would make a different guest's transfer directory look like our own.
		if parent, err := StoragePhysicalPath(filepath.Dir(path)); err == nil {
			return filepath.Join(parent, filepath.Base(path))
		}
		return path
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	return path
}

// EnvironmentDir is the internal transfer directory, independent of the selected
// project. Existing records and VM names retain their legacy paths.
func EnvironmentDir(profile string) string {
	if saved, err := LoadEnvironmentRecord(profile); err == nil && saved.Directory != "" {
		return saved.Directory
	}
	// CLI and desktop upgrades must retain the same existing virtual disk.
	var legacy struct {
		Workspace string `json:"workspace"`
	}
	if b, err := os.ReadFile(filepath.Join(profile, "workbench.json")); err == nil && json.Unmarshal(b, &legacy) == nil && filepath.IsAbs(legacy.Workspace) {
		if _, err := os.Stat(filepath.Join(profile, "state", "lima", InstanceName(profile, legacy.Workspace), "lima.yaml")); err == nil {
			return legacy.Workspace
		}
	}
	previous := filepath.Clean(profile) + "-workspace"
	if _, err := os.Stat(filepath.Join(profile, "state", "lima", InstanceName(profile, previous), "lima.yaml")); err == nil {
		return previous
	}
	return DefaultEnvironmentDir(profile)
}

func EnvironmentIdentityDir(profile string) string {
	if saved, err := LoadEnvironmentRecord(profile); err == nil && saved.IdentityDirectory != "" {
		return saved.IdentityDirectory
	}
	return EnvironmentDir(profile)
}

// InstanceName is shared by the controller and each Cage CLI subprocess.
// It uses the same spelling as the CLI's AbsDir, including Windows drives.
func InstanceName(profile, workspace string) string {
	if saved, err := LoadEnvironmentRecord(profile); err == nil && saved.IdentityDirectory != "" &&
		paths.Equal(paths.Host(filepath.Clean(workspace)), paths.Host(filepath.Clean(saved.Directory))) {
		workspace = saved.IdentityDirectory
	}
	home := filepath.Join(profile, "state", "lima")
	_, err := os.Stat(filepath.Join(profile, locationFile))
	logical := err == nil
	if effective, e := ProfileLimaHome(profile, logical); e == nil {
		home = effective
		logical = true // The effective home is already resolved as needed.
	}
	dir := paths.Host(filepath.Clean(workspace))
	expected := vmname.HomeLimit(home, logical).Name(dir)
	if _, err := os.Stat(filepath.Join(home, expected)); err == nil {
		return expected
	}
	// A profile restored from a different path can contain an instance made
	// under a previous socket limit. Only accept a unique, valid truncation
	// of this exact workspace's name, confirmed by a persistent Lima config.
	entries, _ := os.ReadDir(home)
	var old string
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || !strings.HasSuffix(name, expected[len(expected)-9:]) || vmname.Limit(len(name)).Name(dir) != name {
			continue
		}
		if _, err := os.Stat(filepath.Join(home, name, "lima.yaml")); err != nil {
			continue
		}
		if old != "" {
			return expected
		}
		old = name
	}
	if old != "" {
		return old
	}
	return expected
}
