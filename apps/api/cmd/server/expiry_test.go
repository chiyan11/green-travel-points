package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"greentravelpoints/internal/app"
)

type fakePointsExpirer struct {
	calls atomic.Int64
	err   error
}

func (f *fakePointsExpirer) ExpirePointsSystem(ctx context.Context) (app.ExpireResult, error) {
	f.calls.Add(1)
	if f.err != nil {
		return app.ExpireResult{}, f.err
	}
	return app.ExpireResult{Batches: 1, Points: 100, Accounts: 1}, nil
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// TestRunPointsExpirerDisabled：interval<=0 或依赖为空时立即返回，不触发任何清算。
func TestRunPointsExpirerDisabled(t *testing.T) {
	cases := []struct {
		name     string
		interval time.Duration
		exp      pointsExpirer
		logger   *slog.Logger
	}{
		{"interval=0", 0, &fakePointsExpirer{}, discardLogger()},
		{"interval=-1", -time.Minute, &fakePointsExpirer{}, discardLogger()},
		{"nil expirer", time.Minute, nil, discardLogger()},
		{"nil logger", time.Minute, &fakePointsExpirer{}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			done := make(chan struct{})
			go func() {
				runPointsExpirer(context.Background(), tc.exp, tc.logger, tc.interval)
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(200 * time.Millisecond):
				t.Fatalf("关闭状态应立即返回")
			}
			if f, ok := tc.exp.(*fakePointsExpirer); ok && f.calls.Load() != 0 {
				t.Fatalf("关闭状态不应触发清算，实际 %d 次", f.calls.Load())
			}
		})
	}
}

// TestRunPointsExpirerRunsOnTicker：到点就要清算，ctx 取消后退出。
func TestRunPointsExpirerRunsOnTicker(t *testing.T) {
	exp := &fakePointsExpirer{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		runPointsExpirer(ctx, exp, discardLogger(), 5*time.Millisecond)
		close(done)
	}()

	deadline := time.After(2 * time.Second)
	for exp.calls.Load() < 2 {
		select {
		case <-deadline:
			t.Fatalf("2s 内只触发 %d 次清算", exp.calls.Load())
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("ctx 取消后后台任务未退出")
	}
}

// TestRunPointsExpirerKeepsRunningAfterError：单次失败只记日志，下一次继续。
func TestRunPointsExpirerKeepsRunningAfterError(t *testing.T) {
	exp := &fakePointsExpirer{err: errors.New("数据库暂时不可用")}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		runPointsExpirer(ctx, exp, discardLogger(), 5*time.Millisecond)
		close(done)
	}()
	deadline := time.After(2 * time.Second)
	for exp.calls.Load() < 3 {
		select {
		case <-deadline:
			t.Fatalf("失败后没有继续重试，只触发 %d 次", exp.calls.Load())
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	<-done
}
