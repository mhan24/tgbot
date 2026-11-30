package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"time"
)

type completionJob struct {
	uid      int64
	nonce    string
	deadline time.Time
	reply    chan completionResult
}
type completionResult struct {
	status  int
	message string
}
type pollResult struct {
	updates any
	err     error
}

func (b *Bot) submitCompletion(uid int64, nonce string) (int, string) {
	const busy = "机器人暂时繁忙，请稍后重试。"
	job := completionJob{uid: uid, nonce: nonce, deadline: time.Now().Add(45 * time.Second), reply: make(chan completionResult, 1)}
	select {
	case b.jobs <- job:
	default:
		return 503, busy
	}
	timer := time.NewTimer(time.Until(job.deadline))
	defer timer.Stop()
	select {
	case r := <-job.reply:
		return r.status, r.message
	case <-timer.C:
		return 503, busy
	}
}
func (b *Bot) finish(job completionJob) {
	if time.Now().Before(job.deadline) {
		status, msg := b.verification.Complete(job.uid, job.nonce)
		job.reply <- completionResult{status, msg}
	}
}
func (b *Bot) maintenance() {
	now := time.Now()
	for _, task := range []struct {
		name   string
		period time.Duration
		run    func() error
	}{
		{"verification", time.Second, b.verification.Tick}, {"ads", time.Second, b.ads.Drain},
		{"lottery", 5 * time.Second, b.lotteryTick},
		{"processed", 10 * time.Minute, func() error {
			_, err := b.db.Exec("DELETE FROM processed WHERE id <= (SELECT max(id)-5000 FROM processed)")
			return err
		}},
		{"audit", time.Hour, func() error {
			_, err := b.db.Exec("DELETE FROM audit WHERE at < ?", now.AddDate(0, 0, -30).Unix())
			return err
		}},
		{"bin_cache", 24 * time.Hour, b.bin.Prune},
	} {
		if now.Before(b.maintenanceAt[task.name]) {
			continue
		}
		after := task.period
		if err := task.run(); err != nil {
			after = telegramRetryDelay(err, 30*time.Second)
			log.Printf("maintenance %s: %v", task.name, err)
		}
		b.maintenanceAt[task.name] = time.Now().Add(after)
	}
}

func (b *Bot) checkpoint(update M, started int64) error {
	id := num(update["update_id"])
	if id <= 0 {
		return errors.New("invalid Telegram update ID")
	}
	eventTime := started
	for _, key := range []string{"message", "edited_message", "chat_member", "chat_join_request"} {
		if event := obj(update[key]); event != nil {
			if event["edit_date"] != nil {
				eventTime = num(event["edit_date"])
			} else if event["date"] != nil {
				eventTime = num(event["date"])
			}
			break
		}
	}
	var seen bool
	if err := b.db.QueryRow("SELECT EXISTS(SELECT 1 FROM processed WHERE id=?)", id).Scan(&seen); err != nil {
		return err
	}
	if !seen && id != b.awaitingCheckpoint && eventTime >= started {
		if err := b.dispatch(update); err != nil {
			return err
		}
		// A disk failure below must not repeat a successful Telegram action
		// when the same update is delivered again to this running process.
		b.awaitingCheckpoint = id
	}
	tx, err := b.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec("INSERT OR IGNORE INTO processed(id) VALUES(?)", id); err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT OR REPLACE INTO meta(key,value) VALUES('offset',?),('offset_updated',?)", id+1, time.Now().Unix()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	b.awaitingCheckpoint = 0
	return nil
}

// After a week of inactivity Telegram can choose a lower update ID. Offsets
// older than Telegram's 24-hour retention can safely be discarded beforehand.
func (b *Bot) pollCursor(now int64) (offset, updated int64, err error) {
	err = b.db.QueryRow(`SELECT COALESCE((SELECT value FROM meta WHERE key='offset'),0),
		COALESCE((SELECT value FROM meta WHERE key='offset_updated'),0)`).Scan(&offset, &updated)
	if err != nil || offset == 0 || updated > now-48*60*60 {
		return
	}
	// On the first upgrade the age of the checkpoint is unknown. Re-read
	// queued updates from offset zero, retaining the existing deduplication.
	if updated == 0 {
		return 0, 0, nil
	}
	tx, err := b.db.Begin()
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	if _, err = tx.Exec("DELETE FROM processed; DELETE FROM meta WHERE key IN ('offset','offset_updated')"); err != nil {
		return 0, 0, err
	}
	return 0, 0, tx.Commit()
}

// A single outstanding getUpdates call leaves the event loop free to process web
// completions and retries. Telegram sees the next offset only after SQLite commits.
func (b *Bot) poll(ctx context.Context) error {
	if _, err := b.db.Exec("INSERT OR IGNORE INTO meta(key,value) VALUES('start_time',?),('managed_group',?)", time.Now().Unix(), b.group); err != nil {
		return err
	}
	var started, managed int64
	if err := b.db.QueryRow("SELECT (SELECT value FROM meta WHERE key='start_time'),(SELECT value FROM meta WHERE key='managed_group')").Scan(&started, &managed); err != nil {
		return err
	}
	if managed != b.group {
		return fmt.Errorf("此数据库属于主群 %d，请为新主群使用独立的数据目录", managed)
	}
	offset, updated, err := b.pollCursor(time.Now().Unix())
	if err != nil {
		return err
	}
	result := make(chan pollResult, 1)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	next := time.NewTimer(0)
	defer next.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case job := <-b.jobs:
			b.finish(job)
		case <-tick.C:
			b.maintenance()
		case <-next.C:
			now := time.Now().Unix()
			if offset != 0 && updated <= now-48*60*60 {
				offset, updated, err = b.pollCursor(now)
				if err != nil {
					return err
				}
			}
			go func(from int64) {
				params := M{"offset": from, "timeout": 20, "allowed_updates": []string{"message", "edited_message", "chat_member", "chat_join_request", "callback_query"}}
				var r any
				var err error
				if client, ok := b.api.(interface {
					CallContext(context.Context, string, M) (any, error)
				}); ok {
					r, err = client.CallContext(ctx, "getUpdates", params)
				} else {
					r, err = b.api.Call("getUpdates", params)
				}
				result <- pollResult{r, err}
			}(offset)
		case batch := <-result:
			if ctx.Err() != nil {
				return nil
			}
			err := batch.err
			if err == nil {
				for _, entry := range list(batch.updates) {
					if ctx.Err() != nil {
						return nil
					}
					update := obj(entry)
					err = b.checkpoint(update, started)
					if err != nil {
						break
					}
					offset = num(update["update_id"]) + 1
					updated = time.Now().Unix()
					// One batch can contain 100 updates with slow API calls.
					select {
					case job := <-b.jobs:
						b.finish(job)
					default:
					}
					select {
					case <-tick.C:
						b.maintenance()
					default:
					}
				}
			}
			var delay time.Duration
			if err != nil {
				var apiErr *APIError
				if errors.As(err, &apiErr) && apiErr.Code == 401 {
					return err
				}
				delay = telegramRetryDelay(err, 5*time.Second)
				log.Printf("poll: %v; retry in %s", err, delay)
			}
			next.Reset(delay)
		}
	}
}

func (b *Bot) run(ctx context.Context) error {
	if err := b.identify(); err != nil {
		return err
	}
	handler, err := newTurnstileHandler(b.cfg, b.submitCompletion)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", ":8787")
	if err != nil {
		return err
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 65 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16384}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopped := make(chan error, 1)
	go func() { err := server.Serve(listener); stopped <- err; cancel() }()
	log.Printf("Started %s", b.status())
	b.ai.ctx = ctx
	err = b.poll(ctx)
	cancel()
	server.Close()
	b.chatAI.workers.Wait()
	if serveErr := <-stopped; serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		return fmt.Errorf("verification HTTP: %w", serveErr)
	}
	return err
}
