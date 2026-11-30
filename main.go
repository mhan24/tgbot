package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

const usage = "用法: tgbot [--configure [KEY ...] | --check | --update-commands | --healthcheck]"

func checkDatabase(db *sql.DB) error {
	var result string
	if err := db.QueryRow("PRAGMA quick_check(1)").Scan(&result); err != nil {
		return err
	}
	if result != "ok" {
		return errors.New("SQLite 完整性检查失败")
	}
	var table string
	err := db.QueryRow(`SELECT "table" FROM pragma_foreign_key_check LIMIT 1`).Scan(&table)
	if errors.Is(err, sql.ErrNoRows) {
		return checkVerificationSchema(db)
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("SQLite 表 %s 存在失去关联记录的外键", table)
}

func healthcheck(path string) error {
	db, err := openDB(path, true)
	if err != nil {
		return err
	}
	defer db.Close()
	var raw string
	if err := db.QueryRow("SELECT value FROM settings WHERE key='TURNSTILE_URL'").Scan(&raw); err != nil {
		return err
	}
	target, err := url.Parse(raw)
	if err != nil {
		return errors.New("invalid verification URL")
	}
	target.Scheme = "http"
	target.Host = "127.0.0.1:8787"
	target.User = nil
	client := &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Get(target.String())
	if err != nil {
		return errors.New("verification HTTP listener unreachable")
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("verification page returned HTTP %d", res.StatusCode)
	}
	return nil
}

func runCLI(path string, args []string) error {
	mode := ""
	if len(args) > 0 {
		mode = args[0]
	}
	if mode != "--configure" && len(args) > 1 {
		return errors.New(usage)
	}
	switch mode {
	case "--help", "-h":
		fmt.Println(usage)
		return nil
	case "--healthcheck":
		return healthcheck(path)
	case "", "--configure", "--check", "--update-commands":
	default:
		return errors.New(usage)
	}
	if mode == "" {
		// The event loop and its moderation jobs have one owner per data volume.
		dir, err := os.Open(filepath.Dir(path))
		if err != nil {
			return err
		}
		defer dir.Close()
		if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			if errors.Is(err, syscall.EWOULDBLOCK) {
				return errors.New("此数据目录已有机器人进程在运行")
			}
			return fmt.Errorf("无法锁定机器人数据目录: %w", err)
		}
	}
	db, err := openDB(path, mode == "--check" || mode == "--update-commands")
	if err != nil {
		return err
	}
	defer db.Close()
	if mode == "--configure" {
		return configure(db, args[1:], os.Stdin, os.Stdout)
	}
	cfg, err := readSettings(db)
	if err != nil {
		return err
	}
	if len(cfg) == 0 {
		return errors.New("首次启动请先运行 docker compose run --rm bot --configure。")
	}
	group, err := strconv.ParseInt(cfg["GROUP_ID"], 10, 64)
	if err != nil || group >= 0 {
		return errors.New("GROUP_ID 需要填写超级群的负数 ID")
	}
	if err := checkDatabaseOwner(db, group, 0); err != nil {
		return err
	}
	if mode == "--update-commands" {
		if cfg["TELEGRAM_BOT_TOKEN"] == "" {
			return errors.New("同步菜单需要 TELEGRAM_BOT_TOKEN 和有效的 GROUP_ID。")
		}
		b := &Bot{db: db, group: group, api: NewTelegram(cfg["TELEGRAM_BOT_TOKEN"])}
		if err := b.identifyBot(); err != nil {
			return err
		}
		return updateCommands(b.api, group)
	}
	if mode == "--check" {
		if err := checkDatabase(db); err != nil {
			return err
		}
	}
	b, err := configuredBot(db, cfg, nil)
	if err != nil {
		return err
	}
	if mode == "--check" {
		if err := b.identify(); err != nil {
			return err
		}
		fmt.Printf("ok %s webhook=-\n", b.status())
		return nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return b.run(ctx)
}
func main() {
	syscall.Umask(0077)
	if err := runCLI(databasePath, os.Args[1:]); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}
