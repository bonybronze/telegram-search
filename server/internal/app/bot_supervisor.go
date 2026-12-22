package app

import (
	"context"
	"log"
	"time"
)

// runRecovered executes one worker iteration without allowing a panic in a
// background goroutine to terminate the whole web process. The caller decides
// whether and when to restart the worker.
func runRecovered(name string, fn func()) (panicked bool) {
	defer func() {
		if recovered := recover(); recovered != nil {
			panicked = true
			// Do not print recovered values: a panic may include user content or
			// credentials. The worker name is enough to correlate the restart.
			log.Printf("%s worker panicked; restarting", name)
		}
	}()
	fn()
	return false
}

func supervisorBackoff(ctx context.Context, delay time.Duration) bool {
	if delay < time.Second {
		delay = time.Second
	}
	if delay > 30*time.Second {
		delay = 30 * time.Second
	}
	return waitContext(ctx, delay)
}

// RunBotSupervisor keeps the Telegram receiver alive across transient lock,
// database, network and unexpected worker failures. aaPanel/systemd can still
// restart the process for a fatal HTTP failure; receiver failures no longer
// take the web service down with them.
func (a *App) RunBotSupervisor(ctx context.Context) error {
	backoff := time.Second
	for ctx.Err() == nil {
		var runErr error
		panicked := runRecovered("telegram", func() {
			runErr = a.RunBot(ctx)
		})
		if ctx.Err() != nil {
			return nil
		}
		if panicked {
			runErr = context.Canceled
		}
		if runErr != nil && runErr != context.Canceled {
			log.Printf("Telegram worker stopped (%T); retrying in %s", runErr, backoff)
		} else if runErr == nil {
			log.Printf("Telegram worker exited unexpectedly; retrying in %s", backoff)
		}
		if !supervisorBackoff(ctx, backoff) {
			return nil
		}
		if backoff < 30*time.Second {
			backoff *= 2
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
		}
	}
	return nil
}
