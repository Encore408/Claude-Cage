package workbench

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/Lee-xeo/Claude-Cage/internal/cage"
	"github.com/Lee-xeo/Claude-Cage/internal/host"
	"github.com/Lee-xeo/Claude-Cage/internal/paths"
)

const projectBindingFile = "bound-project"

// ProjectEnvironmentConfig selects a separate workload controller and guest.
// Its identity comes from the host launcher, never from an MCP request.
func ProjectEnvironmentConfig(baseConfig, directory string) (config, root string, err error) {
	base := filepath.Dir(baseConfig)
	if cage.IsProjectEnvironment(base) {
		base = filepath.Dir(filepath.Dir(base))
	}
	root, err = validateWorkspace(directory, base)
	if err != nil {
		return "", "", err
	}
	if strings.ContainsFunc(root, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) {
		return "", "", errors.New("项目路径包含无法在授权窗口中显示的字符")
	}
	profile := cage.ProjectEnvironmentProfile(base, root)
	for _, dir := range []string{filepath.Dir(profile), profile} {
		if err := host.EnsurePrivateDir(dir); err != nil {
			return "", "", err
		}
	}
	marker := filepath.Join(profile, projectBindingFile)
	if err := host.CreatePrivateFile(marker, []byte(root)); err != nil && !errors.Is(err, os.ErrExist) {
		return "", "", err
	}
	saved, err := readProjectBinding(profile)
	if err != nil {
		return "", "", err
	}
	if saved != root {
		return "", "", errors.New("项目环境的绑定记录与所选目录不一致")
	}
	return filepath.Join(profile, "config.json"), root, nil
}

func readProjectBinding(profile string) (string, error) {
	if !cage.IsProjectEnvironment(profile) {
		if _, err := os.Lstat(filepath.Join(profile, projectBindingFile)); err == nil {
			return "", errors.New("项目绑定与环境配置的位置不匹配")
		} else if !os.IsNotExist(err) {
			return "", err
		}
		return "", nil
	}
	file := filepath.Join(profile, projectBindingFile)
	if err := host.CheckPrivateFile(file); err != nil {
		return "", fmt.Errorf("无法读取项目环境的绑定记录: %w", err)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	root := string(data)
	base := filepath.Dir(filepath.Dir(profile))
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || profile != cage.ProjectEnvironmentProfile(base, root) {
		return "", errors.New("项目环境的绑定记录无效")
	}
	return root, nil
}

// Both arguments are canonical host paths. Check an ancestor's file identity
// too on filesystems that may distinguish paths differing only in case.
func inProjectEnvironment(root, dir string) bool {
	for path := dir; ; path = filepath.Dir(path) {
		if path == root {
			return true
		}
		if paths.Equal(path, root) {
			a, errA := os.Stat(path)
			b, errB := os.Stat(root)
			return errA == nil && errB == nil && os.SameFile(a, b)
		}
		if filepath.Dir(path) == path {
			return false
		}
	}
}

func (s *Server) checkBoundProject(dir string) error {
	if s.projectRoot == "" {
		return nil
	}
	real, err := paths.Resolve(s.projectRoot)
	if err != nil || real != s.projectRoot || !inProjectEnvironment(s.projectRoot, dir) {
		return errors.New("此环境只能使用绑定的项目目录")
	}
	return nil
}
