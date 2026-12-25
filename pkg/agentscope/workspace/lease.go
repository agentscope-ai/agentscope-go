package workspace

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/httpx"
)

// ErrLeaseLost means the provider confirmed that a managed sandbox is gone.
// The workspace does not automatically recreate it or restore its files.
var ErrLeaseLost = errors.New("workspace: sandbox lease lost")

type workspaceLease struct {
	gate     chan struct{}
	duration time.Duration
	interval time.Duration
	next     time.Time
	deadline time.Time
	terminal error
	now      func() time.Time
	once     sync.Once
}

func newWorkspaceLease(duration, interval time.Duration) *workspaceLease {
	now := time.Now()
	return &workspaceLease{duration: duration, interval: interval, next: now.Add(interval), deadline: now.Add(duration), now: time.Now}
}

// prepare serializes renewal without making callers wait past cancellation.
// A local deadline is only a retry hint: only the provider confirms lease loss.
func (l *workspaceLease) prepare(ctx context.Context, renew func(context.Context) error) error {
	if l == nil {
		return ctx.Err()
	}
	l.once.Do(func() { l.gate = make(chan struct{}, 1) })
	select {
	case l.gate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-l.gate }()
	if err := ctx.Err(); err != nil {
		return err
	}
	if l.terminal != nil {
		return l.terminal
	}
	now := l.now()
	if now.Before(l.next) {
		return nil
	}
	err := renew(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if err == nil {
		l.next = now.Add(l.interval)
		// Anchor conservatively at request start, not response receipt.
		l.deadline = now.Add(l.duration)
		return nil
	}
	var status *httpx.StatusError
	if errors.As(err, &status) {
		switch status.StatusCode {
		case 404, 410:
			l.terminal = fmt.Errorf("%w: %w", ErrLeaseLost, err)
			return l.terminal
		case 400, 401, 403:
			l.terminal = err
			return err
		}
	}
	delay := min(5*time.Second, l.interval)
	remaining := l.deadline.Sub(l.now())
	if remaining > 0 {
		delay = min(delay, remaining/2)
	}
	if delay <= 0 {
		delay = time.Nanosecond
	}
	l.next = l.now().Add(delay)
	agentscope.Log().WithError(err).Warn("workspace: sandbox renewal failed; retry scheduled")
	return nil
}

func leaseConfig(provider string, lease, interval time.Duration) (time.Duration, time.Duration, error) {
	return leaseConfigWithUnit(provider, lease, interval, time.Second, "second")
}

func leaseConfigWithUnit(provider string, lease, interval, unit time.Duration, unitName string) (time.Duration, time.Duration, error) {
	if lease < -1 {
		return 0, 0, fmt.Errorf("%s: Lease must be -1, zero or positive", provider)
	}
	if lease == -1 {
		if interval != 0 {
			return 0, 0, fmt.Errorf("%s: RenewInterval requires an active lease", provider)
		}
		return 0, 0, nil
	}
	if lease == 0 {
		lease = 30 * time.Minute
	}
	// Whole provider units avoid promising a lifetime that cannot be represented.
	if lease < 2*unit || lease%unit != 0 {
		return 0, 0, fmt.Errorf("%s: Lease must be whole %ss and at least two %ss", provider, unitName, unitName)
	}
	if interval == 0 {
		interval = lease / 2
	}
	if interval < unit || interval >= lease {
		return 0, 0, fmt.Errorf("%s: RenewInterval must be at least one %s and less than Lease", provider, unitName)
	}
	return lease, interval, nil
}
