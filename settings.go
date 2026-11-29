package main

import (
	"bufio"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"

	_ "github.com/mattn/go-sqlite3"
	"golang.org/x/term"
)

const databasePath = "/var/lib/tgbot/bot.sqlite3"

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
	if readonly {
		query.Set("mode", "ro")
	} else {
		query.Set("_journal_mode", "WAL")
		query.Set("_synchronous", "NORMAL")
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
func readSettings(db *sql.DB) (map[string]string, error) {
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
			if n, e := strconv.ParseInt(value, 10, 64); e != nil || n == 0 {
				return fmt.Errorf("%s 需要有效的数字 ID。", key)
			}
		}
		if value == "-" {
			value = ""
		}
		changes[key] = value
		current[key] = value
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
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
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
	if err := tx.Commit(); err != nil {
		return err
	}
	fmt.Fprintln(output, "配置已保存到 SQLite。")
	return nil
}
