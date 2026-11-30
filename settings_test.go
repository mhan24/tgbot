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
	for _, tc := range []struct{ key, value string }{{"GROUP_ID", "27"}, {"CHANNEL_ID", "-010"}, {"TELEGRAM_CHANNEL", "https://t.me/"}} {
		if err := submit([]string{"AI_MODEL", tc.key}, "discarded\n"+tc.value+"\n"); err == nil {
			t.Fatal("accepted invalid setting", tc.key)
		}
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

func TestForeignKeysEnforcedAcrossConnections(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "db.sqlite3"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("CREATE TABLE parent(id INTEGER PRIMARY KEY); CREATE TABLE child(parent_id INTEGER REFERENCES parent(id))"); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		conn, err := db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, err := conn.ExecContext(t.Context(), "INSERT INTO child VALUES(1)"); err == nil || !strings.Contains(err.Error(), "FOREIGN KEY constraint failed") {
			t.Fatalf("orphan insert: %v", err)
		}
	}
}

func TestReadOnlyCommandsLeaveUnconfiguredPathEmpty(t *testing.T) {
	for _, mode := range []string{"--check", "--update-commands", "--healthcheck"} {
		path := filepath.Join(t.TempDir(), "bot.sqlite3")
		if err := runCLI(path, []string{mode}); err == nil {
			t.Fatal("empty configuration accepted", mode)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("read-only command created database", mode, err)
		}
	}
}

func TestGroupChangeProtectsAnInitializedDatabase(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "test.sqlite3"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := saveSettings(db, map[string]string{"GROUP_ID": "-10", "CHANNEL_ID": "-12"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := saveSettings(db, map[string]string{"GROUP_ID": "-11"}, io.Discard); err != nil {
		t.Fatal("initial setup can correct the group", err)
	}
	if _, err := db.Exec("CREATE TABLE meta(key TEXT PRIMARY KEY,value TEXT); INSERT INTO meta VALUES('start_time','100')"); err != nil {
		t.Fatal(err)
	}
	changes := map[string]string{"GROUP_ID": "-10", "AI_MODEL": "changed"}
	if err := saveSettings(db, changes, io.Discard); err == nil {
		t.Fatal("older live database could change groups")
	}
	if _, err := db.Exec("INSERT INTO meta VALUES('managed_group','-11')"); err != nil {
		t.Fatal(err)
	}
	if err := saveSettings(db, changes, io.Discard); err == nil {
		t.Fatal("bound database could change groups")
	}
	if err := saveSettings(db, map[string]string{"GROUP_ID": "-11", "CHANNEL_ID": "-13"}, io.Discard); err != nil {
		t.Fatal("same group with new channel", err)
	}
	cfg, err := readSettings(db)
	if err != nil || cfg["GROUP_ID"] != "-11" || cfg["AI_MODEL"] != "" {
		t.Fatal("failed group change was committed", err)
	}
	if _, err := db.Exec("UPDATE settings SET value='-14' WHERE key='GROUP_ID'"); err != nil {
		t.Fatal(err)
	}
	if err := checkDatabaseOwner(db, -14, 0); err == nil {
		t.Fatal("direct settings edit overrode group binding")
	}
}

func TestConcurrentSettingsEditsValidateCommittedPair(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "settings.sqlite3"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := saveSettings(db, map[string]string{"GROUP_ID": "-100", "CHANNEL_ID": "-200"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	done := make(chan error, 2)
	for _, key := range []string{"GROUP_ID", "CHANNEL_ID"} {
		go func() {
			<-start
			done <- saveSettings(db, map[string]string{key: "-300"}, io.Discard)
		}()
	}
	close(start)
	first, second := <-done, <-done
	if (first == nil) == (second == nil) {
		t.Fatalf("expected one edit to commit: %v / %v", first, second)
	}
	cfg, err := readSettings(db)
	if err != nil || cfg["GROUP_ID"] == cfg["CHANNEL_ID"] {
		t.Fatal("inconsistent group and channel", err)
	}
}

func TestPreflightRejectsIncompatibleVerificationWithoutMutatingSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bot.sqlite3")
	db, err := openDB(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("INSERT INTO settings VALUES('GROUP_ID','-10'); CREATE TABLE verification(uid INTEGER)"); err != nil {
		t.Fatal(err)
	}
	err = runCLI(path, []string{"--check"})
	if err == nil || !strings.Contains(err.Error(), "incompatible verification schema") {
		t.Fatal(err)
	}
	var tables int
	if err := db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE type='table'").Scan(&tables); err != nil || tables != 2 {
		t.Fatal("preflight mutated schema", tables, err)
	}
}
