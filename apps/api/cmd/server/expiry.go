package main

import (
	"context"
	"log/slog"
	"time"

	"greentravelpoints/internal/app"
)

// pointsExpireTimeout 是单次后台过期清算的预算。清算按账户逐个加锁，
// 正常情况下几十毫秒；给足余量避免共享库慢查询被误判为超时。
const pointsExpireTimeout = 2 * time.Minute

// pointsExpirer 只暴露后台任务需要的那个方法，方便测试替换成假实现。
type pointsExpirer interface {
	ExpirePointsSystem(ctx context.Context) (app.ExpireResult, error)
}

// runPointsExpirer 每 interval 触发一次过期清算，直到 ctx 取消。
// interval <= 0 表示关闭常驻任务（只保留管理员手动接口），函数立即返回。
// 单次失败只记日志、不退出：下一次 tick 继续，避免一次慢查询把后台任务打死。
func runPointsExpirer(ctx context.Context, exp pointsExpirer, logger *slog.Logger, interval time.Duration) {
	if interval <= 0 || exp == nil || logger == nil {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runCtx, cancel := context.WithTimeout(ctx, pointsExpireTimeout)
			res, err := exp.ExpirePointsSystem(runCtx)
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					return // 进程正在退出，不是清算失败
				}
				logger.Warn("定时过期清算失败", "err", err)
				continue
			}
			if res.Batches > 0 {
				logger.Info("定时过期清算完成",
					"batches", res.Batches, "points", res.Points, "accounts", res.Accounts)
			}
		}
	}
}
