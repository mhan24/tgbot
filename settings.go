package main

import (
	"bufio"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/mattn/go-sqlite3"
	"golang.org/x/term"
)

const databasePath = "/var/lib/tgbot/bot.sqlite3"

const (
	minVerifySeconds, maxVerifySeconds = 30, 300
	minAISeconds, maxAISeconds         = 10, 180
	minAdThreshold, maxAdThreshold     = 0.5, 0.99
)

var setupKeys = []string{"TELEGRAM_BOT_TOKEN", "GROUP_ID", "CHANNEL_ID", "TELEGRAM_CHANNEL", "TURNSTILE_URL", "TURNSTILE_SITE_KEY", "TURNSTILE_SECRET_KEY"}

type settingOption struct{ required, secret bool }

var options = map[string]settingOption{
	"TELEGRAM_BOT_TOKEN":   {required: true, secret: true},
	"GROUP_ID":             {required: true},
	"CHANNEL_ID":           {required: true},
	"TELEGRAM_CHANNEL":     {},
	"TURNSTILE_URL":        {required: true},
	"TURNSTILE_SITE_KEY":   {required: true},
	"TURNSTILE_SECRET_KEY": {required: true, secret: true},
	"TELEGRAM_GROUP":       {}, "VERIFY_SECONDS": {},
	"AI_API_BASE": {}, "AI_API_KEY": {secret: true}, "AI_MODEL": {},
	"AI_TIMEOUT": {}, "AI_PROMPT": {}, "AI_THINKING_STICKER": {},
	"EXA_API_KEY": {secret: true}, "TYPESAFE_API_KEY": {secret: true},
	"TYPESAFE_MODEL": {}, "AD_THRESHOLD": {},
}

func openDB(path string, readonly bool) (*sql.DB, error) {
	file := url.URL{Scheme: "file", Path: path}
	query := file.Query()
	query.Set("_busy_timeout", "5000")
	query.Set("_foreign_keys", "on")
	if readonly {
		query.Set("mode", "ro")
	} else {
		query.Set("_journal_mode", "WAL")
		query.Set("_synchronous", "NORMAL")
		// Explicit transactions on the writable pool read and then update shared state.
		query.Set("_txlock", "immediate")
	}
	file.RawQuery = query.Encode()
	db, err := sql.Open("sqlite3", file.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	if !readonly {
		_, err = db.Exec("CREATE TABLE IF NOT EXISTS settings(key TEXT PRIMARY KEY,value TEXT NOT NULL)")
	} else {
		err = db.Ping()
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}
func temporaryDatabaseError(err error) bool {
	var sqliteErr sqlite3.Error
	if errors.As(err, &sqliteErr) {
		switch sqliteErr.Code {
		case sqlite3.ErrBusy, sqlite3.ErrLocked, sqlite3.ErrIoErr, sqlite3.ErrFull, sqlite3.ErrReadonly, sqlite3.ErrCantOpen:
			return true
		}
	}
	return false
}

func readSettings(db interface {
	Query(string, ...any) (*sql.Rows, error)
}) (map[string]string, error) {
	rows, err := db.Query("SELECT key,value FROM settings")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cfg := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		cfg[k] = v
	}
	return cfg, rows.Err()
}

func configuredChats(cfg map[string]string) (int64, int64, error) {
	group, err := strconv.ParseInt(cfg["GROUP_ID"], 10, 64)
	if err != nil || group >= 0 {
		return 0, 0, errors.New("GROUP_ID 需要填写超级群的负数 ID")
	}
	channel, err := strconv.ParseInt(cfg["CHANNEL_ID"], 10, 64)
	if err != nil || channel >= 0 || group == channel {
		return 0, 0, errors.New("CHANNEL_ID 需要填写与主群不同的频道负数 ID")
	}
	if value := cfg["TELEGRAM_CHANNEL"]; value != "" && channelLink(value) == "" {
		return 0, 0, errors.New("TELEGRAM_CHANNEL 需要填写频道用户名或 Telegram 邀请链接")
	}
	return group, channel, nil
}

func validateNumericSettings(cfg map[string]string) error {
	for _, setting := range []struct {
		key      string
		min, max int
	}{{"VERIFY_SECONDS", minVerifySeconds, maxVerifySeconds}, {"AI_TIMEOUT", minAISeconds, maxAISeconds}} {
		if raw := cfg[setting.key]; raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < setting.min || n > setting.max {
				return fmt.Errorf("%s 需要填写 %d 到 %d 之间的整数秒数", setting.key, setting.min, setting.max)
			}
		}
	}
	if raw := cfg["AD_THRESHOLD"]; raw != "" {
		p, err := strconv.ParseFloat(raw, 64)
		if err != nil || !(p >= minAdThreshold && p <= maxAdThreshold) {
			return fmt.Errorf("AD_THRESHOLD 需要填写 %g 到 %g 之间的数值", minAdThreshold, maxAdThreshold)
		}
	}
	return nil
}

// Verification rows and moderation warnings are local to one managed group.
// Older databases have a start time and the original GROUP_ID in settings.
func checkDatabaseOwner(db interface{ QueryRow(string, ...any) *sql.Row }, group, bot int64) error {
	var hasMeta bool
	if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='meta')").Scan(&hasMeta); err != nil || !hasMeta {
		return err
	}
	var storedGroup, storedBot int64
	err := db.QueryRow(`SELECT coalesce(
		(SELECT value FROM meta WHERE key='managed_group'),
		(SELECT value FROM settings WHERE key='GROUP_ID' AND EXISTS(SELECT 1 FROM meta WHERE key='start_time')),0),
		coalesce((SELECT value FROM meta WHERE key='managed_bot'),0)`).Scan(&storedGroup, &storedBot)
	if err != nil {
		return err
	}
	if storedGroup != 0 && storedGroup != group {
		return fmt.Errorf("此数据库属于主群 %d，请为新主群使用独立的数据目录", storedGroup)
	}
	if bot != 0 && storedBot != 0 && bot != storedBot {
		return fmt.Errorf("此数据库属于机器人 %d，请为其他机器人使用独立的数据目录", storedBot)
	}
	return nil
}

func (b *Bot) bindPollingIdentity() (int64, error) {
	if b.botID <= 0 {
		return 0, errors.New("missing Telegram bot identity")
	}
	tx, err := b.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	current, err := readSettings(tx)
	if err != nil {
		return 0, err
	}
	if !maps.Equal(current, b.cfg) {
		return 0, errors.New("启动期间配置已修改，请重新启动机器人以加载新配置")
	}
	if err := checkDatabaseOwner(tx, b.group, b.botID); err != nil {
		return 0, err
	}
	if _, err := tx.Exec("INSERT OR IGNORE INTO meta(key,value) VALUES('start_time',?),('managed_group',?),('managed_bot',?)", time.Now().Unix(), b.group, b.botID); err != nil {
		return 0, err
	}
	if err := b.refreshLotteryCardSettings(tx); err != nil {
		return 0, err
	}
	var started int64
	if err := tx.QueryRow("SELECT value FROM meta WHERE key='start_time'").Scan(&started); err != nil {
		return 0, err
	}
	return started, tx.Commit()
}

func configure(db *sql.DB, keys []string, input *os.File, output io.Writer) error {
	if len(keys) == 0 {
		keys = setupKeys
	}
	for _, key := range keys {
		if _, ok := options[key]; !ok {
			return fmt.Errorf("未知配置项 %s", key)
		}
	}
	current, err := readSettings(db)
	if err != nil {
		return err
	}
	changes := map[string]string{}
	reader := bufio.NewReader(input)
	fd := int(input.Fd())
	fmt.Fprintln(output, "回车保留原值，输入 - 清除选填项。")
	for _, key := range keys {
		op := options[key]
		state := "选填"
		if current[key] != "" {
			state = "已设置"
		} else if op.required {
			state = "必填"
		}
		fmt.Fprintf(output, "%s（%s）: ", key, state)
		var value string
		if op.secret && term.IsTerminal(fd) {
			bytes, readErr := term.ReadPassword(fd)
			fmt.Fprintln(output)
			if readErr != nil {
				return errors.New("已取消，本次输入未保存。")
			}
			value = strings.TrimSpace(string(bytes))
		} else {
			line, readErr := reader.ReadString('\n')
			if readErr != nil && !(readErr == io.EOF && line != "") {
				return errors.New("已取消，本次输入未保存。")
			}
			value = strings.TrimSpace(line)
		}
		if op.required && (value == "-" || value == "" && current[key] == "") {
			return fmt.Errorf("%s 必填，本次输入未保存。", key)
		}
		if value == "" {
			continue
		}
		if key == "GROUP_ID" || key == "CHANNEL_ID" {
			if n, e := strconv.ParseInt(value, 10, 64); e != nil || n >= 0 {
				return fmt.Errorf("%s 需要填写负数 ID。", key)
			}
		}
		if value == "-" {
			value = ""
		}
		changes[key] = value
		current[key] = value
	}
	return saveSettings(db, changes, output)
}

func saveSettings(db *sql.DB, changes map[string]string, output io.Writer) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if raw, ok := changes["GROUP_ID"]; ok {
		group, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return err
		}
		if err := checkDatabaseOwner(tx, group, 0); err != nil {
			return err
		}
	}
	for key, value := range changes {
		if value == "" {
			_, err = tx.Exec("DELETE FROM settings WHERE key=?", key)
		} else {
			_, err = tx.Exec("INSERT OR REPLACE INTO settings(key,value) VALUES(?,?)", key, value)
		}
		if err != nil {
			return err
		}
	}
	// Validate the effective settings after taking the write lock. Another
	// configure session may have saved changes while this user was typing.
	current, err := readSettings(tx)
	if err != nil {
		return err
	}
	if err := validateNumericSettings(current); err != nil {
		return err
	}
	if current["GROUP_ID"] != "" && current["CHANNEL_ID"] != "" {
		if _, _, err := configuredChats(current); err != nil {
			return err
		}
	}
	ready := true
	for key, op := range options {
		if op.required && current[key] == "" {
			ready = false
			break
		}
	}
	if ready {
		if err := validateTurnstile(current); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	fmt.Fprintln(output, "配置已保存到 SQLite。")
	return nil
}
