package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config 汇总服务运行所需的全部配置，来源为环境变量，附开发环境默认值。
// 生产环境务必覆盖 DB_DSN 与 APP_ENV。
type Config struct {
	Env     string // dev / test / prod
	AppName string

	HTTPAddr            string
	HTTPRequestTimeout  time.Duration
	HTTPShutdownTimeout time.Duration

	DatabaseDSN string
	AuthSecret  string
	// AuthAllowDevHeader 控制是否接受 X-User-Id 开发身份头；仅开发环境允许开启。
	AuthAllowDevHeader bool
	DBMaxOpenConns     int
	DBMaxIdleConns     int
	DBConnMaxLifetime  time.Duration

	// PointsExpireInterval 是后台过期清算的触发间隔；0 表示不启动常驻任务，
	// 只保留 POST /api/v1/admin/points/expire 手动清算。
	PointsExpireInterval time.Duration
}

// DefaultDatabaseDSN 与 deploy/docker-compose.yml 中的 MySQL 服务保持一致。
const DefaultDatabaseDSN = "greentravel:greentravel@tcp(127.0.0.1:3306)/green_travel_points?parseTime=true&loc=Local&charset=utf8mb4"

// Load 读取环境变量并做基本校验。
func Load() (Config, error) {
	env := getEnv("APP_ENV", "dev")
	authSecret := getEnv("AUTH_SECRET", "")
	if env != "prod" && authSecret == "" {
		authSecret = "dev-only-change-me"
	}
	cfg := Config{
		Env:                 env,
		AppName:             getEnv("APP_NAME", "green-travel-points-api"),
		HTTPAddr:            getEnv("HTTP_ADDR", ":8080"),
		HTTPRequestTimeout:  getEnvDuration("HTTP_REQUEST_TIMEOUT", 15*time.Second),
		HTTPShutdownTimeout: getEnvDuration("HTTP_SHUTDOWN_TIMEOUT", 10*time.Second),
		DatabaseDSN:         getEnv("DB_DSN", DefaultDatabaseDSN),
		AuthSecret:          authSecret,
		AuthAllowDevHeader:  getEnvBool("AUTH_ALLOW_DEV_HEADER", false),
		DBMaxOpenConns:      getEnvInt("DB_MAX_OPEN_CONNS", 20),
		DBMaxIdleConns:      getEnvInt("DB_MAX_IDLE_CONNS", 10),
		DBConnMaxLifetime:   getEnvDuration("DB_CONN_MAX_LIFETIME", 30*time.Minute),
	}
	if cfg.HTTPAddr == "" {
		return Config{}, fmt.Errorf("config: HTTP_ADDR 不能为空")
	}
	if cfg.DatabaseDSN == "" {
		return Config{}, fmt.Errorf("config: DB_DSN 不能为空")
	}
	if cfg.Env == "prod" && cfg.AuthSecret == "" {
		return Config{}, fmt.Errorf("config: AUTH_SECRET 不能为空（APP_ENV=prod）")
	}
	if cfg.Env != "dev" && cfg.AuthAllowDevHeader {
		return Config{}, fmt.Errorf("config: 仅 APP_ENV=dev 时允许开启 AUTH_ALLOW_DEV_HEADER")
	}
	// 过期清算是运维开关，拼错（比如 1h30）不能静默当成 0 关掉，这里严格解析。
	if raw := os.Getenv("POINTS_EXPIRE_INTERVAL"); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return Config{}, fmt.Errorf("config: POINTS_EXPIRE_INTERVAL 无法解析（%q），示例 30m、1h", raw)
		}
		cfg.PointsExpireInterval = d
	}
	if cfg.PointsExpireInterval < 0 {
		return Config{}, fmt.Errorf("config: POINTS_EXPIRE_INTERVAL 不能为负数（0 表示关闭）")
	}
	if cfg.PointsExpireInterval > 0 && cfg.PointsExpireInterval < time.Minute {
		return Config{}, fmt.Errorf("config: POINTS_EXPIRE_INTERVAL 最短 1m（0 表示关闭）")
	}
	return cfg, nil
}

func getEnv(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return fallback
}

func getEnvInt(key string, fallback int) int {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}

func getEnvBool(key string, fallback bool) bool {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "1", "true", "yes", "on":
			return true
		case "0", "false", "no", "off":
			return false
		}
	}
	return fallback
}

func getEnvDuration(key string, fallback time.Duration) time.Duration {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return fallback
}
