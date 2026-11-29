package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigurePersistsOnlyCompleteEdits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bot.sqlite3")
	if err := healthcheck(path); err == nil {
		t.Fatal("unconfigured instance healthy")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("health check created a database")
	}
	db, err := openDB(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	submit := func(keys []string, values string) error {
		t.Helper()
		input, write, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(write, values); err != nil {
			t.Fatal(err)
		}
		write.Close()
		defer input.Close()
		var prompts bytes.Buffer
		err = configure(db, keys, input, &prompts)
		if strings.Contains(prompts.String(), "my-secret") {
			t.Fatal("echoed supplied secret")
		}
		return err
	}
	if err := submit(nil, "my-secret-token\n-10\n-20\n\nhttps://v.example/join\nsite-key\nmy-secret-cf\n"); err != nil {
		t.Fatal(err)
	}
	if err := submit([]string{"AI_MODEL", "GROUP_ID"}, "discarded\nnot-an-id\n"); err == nil {
		t.Fatal("accepted invalid group")
	}
	if err := submit([]string{"TURNSTILE_SECRET_KEY", "GROUP_ID"}, "discarded\n"); err == nil {
		t.Fatal("accepted partial input")
	}
	if err := submit([]string{"AI_MODEL", "GROUP_ID"}, "new-model\n\n"); err != nil {
		t.Fatal(err)
	}
	if err := submit([]string{"AI_MODEL"}, "-\n"); err != nil {
		t.Fatal(err)
	}
	reopened, err := openDB(path, true)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	cfg, err := readSettings(reopened)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg) != 6 || cfg["GROUP_ID"] != "-10" || cfg["TURNSTILE_SECRET_KEY"] != "my-secret-cf" || cfg["TELEGRAM_BOT_TOKEN"] != "my-secret-token" {
		t.Fatal("settings not persisted as expected")
	}
}

func TestExistingConfigurationIgnoresEnvironment(t *testing.T) {
	t.Setenv("GROUP_ID", "-900")
	f := makeVerificationFixture(t)
	if f.v.b.group != -1001 {
		t.Fatal("group differs from SQLite configuration")
	}
}
