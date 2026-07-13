package work

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

const configEnv = "WORK_CONFIG"

// Config is the global work configuration loaded from config.toml.
type Config struct {
	Path      string
	Dir       string
	Exists    bool
	Container ContainerConfig
	State     StateConfig
}

// ContainerConfig contains defaults used when a project does not override them.
type ContainerConfig struct {
	BaseImage    string `toml:"base_image"`
	Shell        string `toml:"shell"`
	SSH          bool   `toml:"ssh"`
	ReadOnlyRoot bool   `toml:"read_only_root"`
}

// StateConfig contains local state paths.
type StateConfig struct {
	Root string `toml:"root"`
}

type configFile struct {
	Container ContainerConfig `toml:"container"`
	State     StateConfig     `toml:"state"`
}

// DefaultConfigDir returns the global work config directory.
func DefaultConfigDir() (string, error) {
	if xdgConfigHome := os.Getenv("XDG_CONFIG_HOME"); xdgConfigHome != "" {
		return filepath.Join(xdgConfigHome, "work"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("find home directory: %w", err)
	}
	return filepath.Join(home, ".config", "work"), nil
}

// DefaultConfigPath returns the global work config path.
func DefaultConfigPath() (string, error) {
	dir, err := DefaultConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.toml"), nil
}

// LoadConfig loads and validates a work config file.
func LoadConfig(path string) (*Config, error) {
	expanded, err := resolveConfigPath(path)
	if err != nil {
		return nil, err
	}
	cfg := emptyConfig(expanded)
	if err := ensurePrivateDirIfExists(cfg.Dir, "config directory"); err != nil {
		return nil, err
	}

	info, err := os.Lstat(filepath.Clean(expanded))
	if errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return nil, fmt.Errorf("stat config %s: %w", expanded, err)
	}
	if err := ensurePrivateInfo(expanded, "config file", info, false, 0o600); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Clean(expanded))
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", expanded, err)
	}
	cfg.Exists = true
	if strings.TrimSpace(string(data)) == "" {
		return nil, fmt.Errorf("config %s is empty; run `work init --force` to recreate it", expanded)
	}
	if err := cfg.load(data); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", expanded, err)
	}
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("validate config %s: %w", expanded, err)
	}
	return cfg, nil
}

func resolveConfigPath(path string) (string, error) {
	if path == "" {
		path = os.Getenv(configEnv)
	}
	if path == "" {
		defaultPath, err := DefaultConfigPath()
		if err != nil {
			return "", err
		}
		path = defaultPath
	}
	return expandPath(path)
}

func emptyConfig(path string) *Config {
	return &Config{Path: path, Dir: filepath.Dir(path)}
}

func (c *Config) load(data []byte) error {
	var file configFile
	if err := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(&file); err != nil {
		return err
	}
	c.Container = file.Container
	c.State = file.State
	return nil
}

func (c *Config) validate() error {
	if strings.TrimSpace(c.Container.BaseImage) == "" {
		return errors.New("container.base_image is required")
	}
	if strings.TrimSpace(c.Container.Shell) == "" {
		return errors.New("container.shell is required")
	}
	if strings.TrimSpace(c.State.Root) == "" {
		return errors.New("state.root is required")
	}
	if _, err := expandPath(c.State.Root); err != nil {
		return fmt.Errorf("state.root: %w", err)
	}
	return nil
}

// StateRootPath returns the expanded state root path.
func (c *Config) StateRootPath() (string, error) {
	return expandPath(c.State.Root)
}

func expandPath(path string) (string, error) {
	if strings.ContainsRune(path, '\x00') {
		return "", errors.New("path must not contain NUL")
	}
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("expand %q: %w", path, err)
		}
		if path == "~" {
			return home, nil
		}
		return filepath.Join(home, path[2:]), nil
	}
	return path, nil
}
