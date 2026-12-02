package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/goccy/go-yaml"
)

var ErrEmptyConfigPath = errors.New("config file path is empty")

// LoadConfig 读取 YAML 配置文件并将其反序列化。
func LoadConfig(path string) (*Config, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, ErrEmptyConfigPath
	}

	content, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}

	cfg := &Config{}
	if err := yaml.Unmarshal(content, cfg); err != nil {
		return nil, fmt.Errorf("unmarshal config %q: %w", path, err)
	}

	if password, ok := os.LookupEnv("DREAMREEL_DB_PASSWORD"); ok {
		cfg.Database.Password = password
	}
	if secret, ok := os.LookupEnv("DREAMREEL_JWT_SECRET"); ok {
		cfg.JWT.Secret = secret
	}
	if token, ok := os.LookupEnv("DREAMREEL_INTERNAL_TOKEN"); ok {
		cfg.Internal.Token = token
	}
	if password, ok := os.LookupEnv("DREAMREEL_RABBITMQ_PASSWORD"); ok {
		endpoint, err := url.Parse(cfg.RabbitMQ.URL)
		if err != nil || endpoint.User.Username() == "" {
			return nil, fmt.Errorf("config %q needs a valid rabbitmq.url with a username for DREAMREEL_RABBITMQ_PASSWORD", path)
		}
		endpoint.User = url.UserPassword(endpoint.User.Username(), password)
		cfg.RabbitMQ.URL = endpoint.String()
	}

	return cfg, nil
}

// ParseDuration 解析 duration 字符串
func ParseDuration(s string, fallback time.Duration) time.Duration {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return fallback
	}
	return d
}

// PositiveInt 修正超出范围的配置参数值
func PositiveInt(v, fallback int) int {
	if v <= 0 {
		return fallback
	}
	return v
}
