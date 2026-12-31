package function

import (
	"context"
	"errors"
	"runtime"
	"time"
)

func CurrentSystemPlatform() (string, string) {
	currentOS := runtime.GOOS
	currentArch := runtime.GOARCH

	if currentOS == "windows" || currentOS == "darwin" {
		currentOS = "linux"
	}

	switch currentArch {
	case "amd64":
		currentArch = "amd64"
	case "arm64":
		currentArch = "arm64"
	case "386":
		currentArch = "386"
	case "arm":
		currentArch = "arm"
	default:
		// 默认保持原样
	}

	return currentOS, currentArch
}

type WaitOption struct {
	Timeout  time.Duration // 为零时使用 5 分钟
	Interval time.Duration // 为零时使用 1 秒
}

// Wait 的 option 为 nil 时仅由调用方的 ctx 限制等待时间。
func Wait[T any](ctx context.Context, data T, conditions func(v T) bool, option *WaitOption) error {
	interval := time.Second
	if option != nil {
		if option.Timeout < 0 || option.Interval < 0 {
			return errors.New("wait timeout and interval must be non-negative")
		}
		timeout := option.Timeout
		if timeout == 0 {
			timeout = 5 * time.Minute
		}
		if option.Interval > 0 {
			interval = option.Interval
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if conditions(data) {
				return ctx.Err()
			}
		}
	}
}
