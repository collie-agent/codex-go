package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	PersistenceMySQL  = "mysql"
	PersistenceSQLite = "sqlite"
)

type PersistenceConfig struct {
	Driver string `yaml:"driver"`
	Path   string `yaml:"path"`
}

// LoadPersistence reads only the persistence settings; model configuration is optional.
func LoadPersistence(path string) (PersistenceConfig, error) {
	var document struct {
		Persistence PersistenceConfig `yaml:"persistence"`
	}
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return PersistenceConfig{}, fmt.Errorf("read config %q: %w", path, err)
		}
		if err := yaml.Unmarshal(data, &document); err != nil {
			return PersistenceConfig{}, fmt.Errorf("parse config %q: %w", path, err)
		}
	}
	return document.Persistence.resolve(path)
}

func (persistence PersistenceConfig) resolve(path string) (PersistenceConfig, error) {
	switch persistence.Driver {
	case "", PersistenceMySQL:
		persistence.Driver = PersistenceMySQL
	case PersistenceSQLite:
		if strings.TrimSpace(persistence.Path) == "" {
			return PersistenceConfig{}, fmt.Errorf("persistence.path is required when persistence.driver is sqlite")
		}
	default:
		return PersistenceConfig{}, fmt.Errorf("unknown persistence.driver %q: must be mysql or sqlite", persistence.Driver)
	}
	if persistence.Driver == PersistenceSQLite && !filepath.IsAbs(persistence.Path) {
		// 相对路径属于配置文件的位置，独立于命令启动目录。
		resolved, err := filepath.Abs(filepath.Join(filepath.Dir(path), persistence.Path))
		if err != nil {
			return PersistenceConfig{}, fmt.Errorf("resolve persistence.path: %w", err)
		}
		persistence.Path = resolved
	}
	return persistence, nil
}
