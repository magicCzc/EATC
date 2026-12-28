package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestLoadDefaults 验证空路径返回内置默认配置。
func TestLoadDefaults(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("不应报错: %v", err)
	}
	if cfg.Server.Listen == "" {
		t.Fatalf("默认监听地址不应为空")
	}
	if cfg.Database.DSN == "" {
		t.Fatalf("默认 DSN 不应为空")
	}
}

// TestLoadOverridesDefaults 验证 YAML 覆盖默认值。
func TestLoadOverridesDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cp.yaml")
	content := `
server:
  listen: "127.0.0.1:9999"
database:
  dsn: "postgres://u:p@127.0.0.1:5433/db"
  max_conns: 20
auth:
  token_ttl: 30m
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("写配置文件失败: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("不应报错: %v", err)
	}
	if cfg.Server.Listen != "127.0.0.1:9999" {
		t.Fatalf("监听地址应被覆盖, got=%s", cfg.Server.Listen)
	}
	if cfg.Database.MaxConns != 20 {
		t.Fatalf("max_conns 应被覆盖, got=%d", cfg.Database.MaxConns)
	}
	if cfg.Auth.TokenTTL != 30*time.Minute {
		t.Fatalf("token_ttl 应被覆盖, got=%v", cfg.Auth.TokenTTL)
	}
	// 未覆盖的字段应保留默认值。
	if cfg.Database.MinConns != 2 {
		t.Fatalf("min_conns 应保留默认值 2, got=%d", cfg.Database.MinConns)
	}
}

// TestResolvePathRelativeToConfigDir 验证相对路径以配置文件目录为基准。
//
// 这是关键行为：进程从任何目录启动，路径解析结果都一致。
func TestResolvePathRelativeToConfigDir(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cp.yaml")
	if err := os.WriteFile(path, []byte("server:\n  listen: \"127.0.0.1:1\"\n"), 0o644); err != nil {
		t.Fatalf("写配置文件失败: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("不应报错: %v", err)
	}
	got := cfg.ResolvePath("sub/file.txt")
	want := filepath.Join(dir, "sub", "file.txt")
	if got != want {
		t.Fatalf("相对路径应解析为 %s, got=%s", want, got)
	}
	// 绝对路径原样返回。
	abs := filepath.Join(dir, "abs.txt")
	if cfg.ResolvePath(abs) != abs {
		t.Fatalf("绝对路径应原样返回")
	}
}

// TestValidateRejectsBadValues 验证非法配置被拒绝。
func TestValidateRejectsBadValues(t *testing.T) {
	cases := []struct {
		name string
		cfg  *Config
	}{
		{"监听地址为空", func() *Config {
			c := Default()
			c.Server.Listen = ""
			return c
		}()},
		{"DSN 为空", func() *Config {
			c := Default()
			c.Database.DSN = ""
			return c
		}()},
		{"max_conns 为 0", func() *Config {
			c := Default()
			c.Database.MaxConns = 0
			return c
		}()},
		{"min_conns 大于 max_conns", func() *Config {
			c := Default()
			c.Database.MinConns = 100
			c.Database.MaxConns = 10
			return c
		}()},
		{"密钥为空", func() *Config {
			c := Default()
			c.Auth.SecretKey = ""
			return c
		}()},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := c.cfg.Validate(); err == nil {
				t.Fatalf("应校验失败")
			}
		})
	}
}
