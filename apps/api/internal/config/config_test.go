package config

import (
	"testing"
	"time"
)

func TestLoadRequiresAuthSecretInProd(t *testing.T) {
	t.Setenv("APP_ENV", "prod")
	t.Setenv("AUTH_SECRET", "")

	if _, err := Load(); err == nil {
		t.Fatal("APP_ENV=prod 且 AUTH_SECRET 为空时应返回错误")
	}
}

func TestLoadAcceptsAuthSecretInProd(t *testing.T) {
	t.Setenv("APP_ENV", "prod")
	t.Setenv("AUTH_SECRET", "test-secret")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.AuthSecret != "test-secret" {
		t.Fatalf("AuthSecret = %q", cfg.AuthSecret)
	}
}

func TestLoadDisablesDevHeaderByDefault(t *testing.T) {
	t.Setenv("APP_ENV", "dev")
	t.Setenv("AUTH_ALLOW_DEV_HEADER", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.AuthAllowDevHeader {
		t.Fatal("未显式开启时 AuthAllowDevHeader 必须为 false")
	}
}

func TestLoadAcceptsDevHeaderWhenExplicitlyEnabled(t *testing.T) {
	t.Setenv("APP_ENV", "dev")
	t.Setenv("AUTH_ALLOW_DEV_HEADER", "true")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if !cfg.AuthAllowDevHeader {
		t.Fatal("AUTH_ALLOW_DEV_HEADER=true 时 AuthAllowDevHeader 应为 true")
	}
}

func TestLoadRejectsDevHeaderInProd(t *testing.T) {
	t.Setenv("APP_ENV", "prod")
	t.Setenv("AUTH_SECRET", "test-secret")
	t.Setenv("AUTH_ALLOW_DEV_HEADER", "true")

	if _, err := Load(); err == nil {
		t.Fatal("APP_ENV=prod 且开启开发身份头时应拒绝启动")
	}
}

func TestLoadRejectsDevHeaderOutsideDev(t *testing.T) {
	for _, env := range []string{"test", "staging"} {
		t.Run(env, func(t *testing.T) {
			t.Setenv("APP_ENV", env)
			t.Setenv("AUTH_ALLOW_DEV_HEADER", "true")
			if _, err := Load(); err == nil {
				t.Fatal("非开发环境不允许启用开发身份头")
			}
		})
	}
}

func TestPointsExpireIntervalDefaultsToDisabled(t *testing.T) {
	t.Setenv("APP_ENV", "dev")
	t.Setenv("POINTS_EXPIRE_INTERVAL", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.PointsExpireInterval != 0 {
		t.Fatalf("默认应为 0（关闭），实际 %v", cfg.PointsExpireInterval)
	}
}

func TestPointsExpireIntervalAcceptsDuration(t *testing.T) {
	t.Setenv("APP_ENV", "dev")
	t.Setenv("POINTS_EXPIRE_INTERVAL", "30m")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.PointsExpireInterval != 30*time.Minute {
		t.Fatalf("PointsExpireInterval = %v，期望 30m", cfg.PointsExpireInterval)
	}
}

func TestPointsExpireIntervalRejectsInvalidValues(t *testing.T) {
	cases := []string{"-1m", "30s", "abc"}
	for _, raw := range cases {
		t.Run(raw, func(t *testing.T) {
			t.Setenv("APP_ENV", "dev")
			t.Setenv("POINTS_EXPIRE_INTERVAL", raw)
			if _, err := Load(); err == nil {
				t.Fatalf("POINTS_EXPIRE_INTERVAL=%q 应被拒绝", raw)
			}
		})
	}
}
