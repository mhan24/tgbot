package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	_ "github.com/mattn/go-sqlite3"
)

func queryToolDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "bot.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestUpstreamHTTPJSON(t *testing.T) {
	for _, bad := range []string{"", "[]", "null", `{"a":1} trailing`, `{} {}`} {
		if _, err := decodeObject(strings.NewReader(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != "tgbot/1.0" || r.Header.Get("Accept") != "application/json" || r.Header.Get("Accept-Version") != "3" {
			t.Errorf("headers: %v", r.Header)
		}
		switch r.URL.Path {
		case "/error":
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(429)
			fmt.Fprint(w, strings.Repeat("错", 350))
		default:
			m, err := decodeObject(r.Body)
			if r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" || err != nil || num(m["id"]) != 9007199254740993 {
				t.Error("invalid POST")
			}
			fmt.Fprint(w, `{"id":9007199254740993}`)
		}
	}))
	defer srv.Close()
	header := map[string]string{"Accept-Version": "3"}
	m, err := httpJSON("POST", srv.URL, M{"id": int64(9007199254740993)}, header, time.Second)
	if err != nil || num(m["id"]) != 9007199254740993 {
		t.Fatal(m, err)
	}
	_, err = httpJSON("GET", srv.URL+"/error", nil, header, time.Second)
	var status *HTTPStatus
	if !errors.As(err, &status) || status.Code != 429 || status.RetryAfter != 2*time.Minute || strings.Contains(err.Error(), "错") {
		t.Fatal(err)
	}
	if _, err := decodeObject(strings.NewReader("{}" + strings.Repeat(" ", 16<<20))); err == nil {
		t.Fatal("accepted oversized response")
	}
}

func TestUpstreamRedirectBoundaries(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("private request followed off-origin redirect")
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/same":
			http.Redirect(w, r, "/result", http.StatusTemporaryRedirect)
		case "/result":
			fmt.Fprint(w, `{"ok":true}`)
		default:
			http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
		}
	}))
	defer srv.Close()
	header := map[string]string{"x-api-key": "fixture"}
	if m, err := httpJSON("POST", srv.URL+"/same", M{"query": "fixture"}, header, time.Second); err != nil || !flag(m["ok"]) {
		t.Fatalf("same-origin redirect: %v, %v", m, err)
	}
	if _, err := httpJSON("POST", srv.URL+"/external", M{"query": "fixture"}, header, time.Second); err == nil {
		t.Fatal("accepted off-origin redirect")
	}
	api := NewTelegram("fixture")
	api.base = srv.URL + "/"
	if _, err := api.Call("external", nil); err == nil {
		t.Fatal("accepted off-origin Telegram API redirect")
	}
}

func TestTelegramRepliesAndCancellation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/secret/getMe":
			fmt.Fprint(w, `{"ok":true,"result":{"id":12345678901234567}}`)
		case "/secret/busy":
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(429)
			fmt.Fprint(w, `{"ok":false,"error_code":429,"description":"wait","parameters":{"retry_after":11}}`)
		case "/secret/proxybusy":
			w.Header().Set("Retry-After", "120")
			http.Error(w, "temporarily rate limited", http.StatusTooManyRequests)
		case "/secret/getUpdates":
			fmt.Fprint(w, `{"ok":true,"result":{}}`)
		case "/secret/getChatMember":
			fmt.Fprint(w, `{"ok":true,"result":{"status":"restricted"}}`)
		case "/secret/deleteMessage":
			fmt.Fprint(w, `{"ok":true,"result":false}`)
		case "/secret/null":
			fmt.Fprint(w, `{"ok":true,"result":null}`)
		case "/secret/broken":
			fmt.Fprint(w, `{"ok":true}`)
		case "/secret/revoked":
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"ok":false}`)
		case "/secret/answerCallbackQuery":
			fmt.Fprint(w, `{"ok":true,"result":{}}`)
		default:
			w.WriteHeader(403)
			fmt.Fprint(w, "denied")
		}
	}))
	defer srv.Close()
	api := &TelegramAPI{base: srv.URL + "/secret/", client: srv.Client()}
	data, err := api.Call("getMe", nil)
	if err != nil || num(obj(data)["id"]) != 12345678901234567 {
		t.Fatal(data, err)
	}
	for _, tc := range []struct {
		method    string
		code      int
		wait      int
		permanent bool
	}{{"busy", 429, 30, false}, {"proxybusy", 429, 120, false}, {"broken", 503, 5, false}, {"null", 503, 5, false}, {"getUpdates", 503, 5, false}, {"getChatMember", 503, 5, false}, {"deleteMessage", 503, 5, false}, {"answerCallbackQuery", 503, 5, false}, {"bad", 403, 5, true}, {"revoked", 401, 5, false}} {
		_, err := api.Call(tc.method, nil)
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Code != tc.code || apiErr.RetryAfter != tc.wait || apiErr.Permanent() != tc.permanent || strings.Contains(err.Error(), "/secret/") {
			t.Errorf("%s: %v", tc.method, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = api.CallContext(ctx, "getUpdates", nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestTelegramConfirmsEditedMessage(t *testing.T) {
	for _, tc := range []struct {
		reply string
		ok    bool
	}{
		{`{"message_id":12,"chat":{"id":-42}}`, true},
		{`{"message_id":13,"chat":{"id":-42}}`, false},
		{`{"message_id":12,"chat":{"id":-43}}`, false},
		{`{}`, false}, {`true`, false},
	} {
		t.Run(tc.reply, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprintf(w, `{"ok":true,"result":%s}`, tc.reply)
			}))
			defer s.Close()
			api := &TelegramAPI{base: s.URL + "/", client: s.Client()}
			args := M{"chat_id": int64(-42), "message_id": int64(12)}
			_, err := api.Call("editMessageText", args)
			if (err == nil) != tc.ok {
				t.Fatalf("confirmation error=%v", err)
			}
		})
	}
}

func TestTelegramRequiresCompleteRestrictionState(t *testing.T) {
	for _, tc := range []struct {
		status         string
		until          any
		omitPermission bool
		valid          bool
	}{
		{"kicked", nil, false, false}, {"kicked", "0", false, false},
		{"kicked", -1, false, false}, {"kicked", 0, false, true},
		{"restricted", nil, false, false}, {"restricted", 0, true, false},
		{"restricted", 0, false, true}, {"restricted", 2000000000, false, true},
	} {
		member := M{"user": M{"id": 42}, "status": tc.status}
		if tc.until != nil {
			member["until_date"] = tc.until
		}
		if tc.status == "restricted" {
			member["is_member"] = true
			for _, key := range chatPermissions {
				member[key] = false
			}
			if tc.omitPermission {
				delete(member, "can_send_photos")
			}
		}
		mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			json.NewEncoder(w).Encode(M{"ok": true, "result": member})
		}))
		api := TelegramAPI{base: mock.URL + "/", client: mock.Client()}
		_, err := api.Call("getChatMember", M{"chat_id": -27, "user_id": 42})
		mock.Close()
		var apiErr *APIError
		if (err == nil) != tc.valid || err != nil && (!errors.As(err, &apiErr) || apiErr.Code != 503) {
			t.Errorf("%+v: got %v", tc, err)
		}
	}
}

func TestEightSignificantDecimalDigits(t *testing.T) {
	cases := map[string]string{"0": "0", "7.2000000": "7.2", "0.000012640079": "0.000012640079", "149.123456789": "149.12346", "0.999999995": "1", "1.23456785": "1.2345678", "1.23456795": "1.234568", "999999999999999.99999999": "1000000000000000", "002": "2", "0.0000000000000000001": "0.0000000000000000001"}
	for raw, want := range cases {
		r, _ := new(big.Rat).SetString(raw)
		if got := formatRate(r); got != want {
			t.Errorf("format(%s) = %s; want %s", raw, got, want)
		}
	}
}

func TestExchangeMissingTimestampAndExactInput(t *testing.T) {
	db := queryToolDB(t)
	service, err := NewExchange(db)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("INSERT INTO rates VALUES('USD',0,?,?)", time.Now().Unix(), `{"USD":1,"CNY":7,"BAD":"1e500","EMPTY":null}`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := service.Convert([]string{"123456789", "USD", "CNY"})
	if err != nil || !strings.HasPrefix(got, "123456789 USD = 864197520 CNY") || !strings.Contains(got, "数据时间：来源未提供") {
		t.Fatal(got, err)
	}
	for _, code := range []string{"BAD", "EMPTY"} {
		if _, err := service.Convert([]string{"USD", code}); !errors.Is(err, errRateUnavailable) {
			t.Fatalf("invalid rate %s: %v", code, err)
		}
	}
}

func TestExchangeCacheDecimalAndCooldown(t *testing.T) {
	db := queryToolDB(t)
	service, err := NewExchange(db)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls > 1 {
			w.Header().Set("Retry-After", time.Now().Add(time.Hour).UTC().Format(http.TimeFormat))
			w.WriteHeader(503)
			return
		}
		fmt.Fprint(w, `{"timestamp":1700000000,"rates":{"USD":1,"CNY":7.2,"EUR":0.9,"USDT":1.0001}}`)
	}))
	defer srv.Close()
	service.url = srv.URL
	for _, tc := range []struct {
		args []string
		has  string
	}{{[]string{"2", "eur", "cny"}, "2 EUR = 16 CNY"}, {[]string{"1,000", "USD", "CNY"}, "1000 USD = 7200 CNY"}, {[]string{"12_345.67", "USD", "USD"}, "12345.67 USD = 12345.67 USD"}, {[]string{"USD", "USDT"}, "1.0001 USDT"}} {
		reply, err := service.Convert(tc.args)
		if err != nil || !strings.Contains(reply, tc.has) || !strings.Contains(reply, "2023-11-15 06:13") {
			t.Fatalf("%v %v", reply, err)
		}
	}
	_, err = service.Convert([]string{"USD", "<b>x</b>"})
	if err == nil || !strings.Contains(err.Error(), "&lt;B&gt;X&lt;/B&gt;") {
		t.Fatal(err)
	}
	_, err = service.Convert([]string{"USD", strings.Repeat("X", 4086)})
	if err == nil || !strings.Contains(err.Error(), "暂不支持币种") || len(err.Error()) > 4096 {
		t.Fatal("overlong currency code produced an unsendable error message")
	}
	for _, a := range []string{"0e2", "-2", "1,25", ",010", "1.2,3", "1_00", "1,234_567", "1.123456789", "9999999999999999", ""} {
		if _, err := service.Convert([]string{a, "USD", "CNY"}); err == nil {
			t.Fatal("accepted", a)
		}
	}
	if calls != 1 {
		t.Fatalf("got %d calls", calls)
	}
	if _, err = db.Exec("UPDATE rates SET fetched=1"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := service.Convert([]string{"USD", "CNY"}); !errors.Is(err, errRateUnavailable) {
			t.Fatal(err)
		}
	}
	restarted, err := NewExchange(db)
	if err != nil {
		t.Fatal(err)
	}
	restarted.url = srv.URL
	_, err = restarted.Convert([]string{"USD", "CNY"})
	var until int64
	if !errors.Is(err, errRateUnavailable) || db.QueryRow("SELECT value FROM meta WHERE key='exchange_retry'").Scan(&until) != nil || time.Until(time.Unix(until, 0)) < 50*time.Minute || calls != 2 {
		t.Fatalf("failed cooldown; got %d calls", calls)
	}
}

func TestBINCachingFormattingAndStatusCodes(t *testing.T) {
	db := queryToolDB(t)
	b, err := NewBinLookup(db)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("Accept-Version") != "3" {
			t.Error("missing API version")
		}
		switch r.URL.Path {
		case "/45717360":
			fmt.Fprint(w, `{"scheme":"visa","brand":"PLATINUM BUSINESS","type":"debit","prepaid":true,"country":{"name":"Taiwan (Province of China)","emoji":"🇹🇼","alpha2":"TW","currency":"TWD"},"bank":{"name":"<b>","url":"https://example.org","phone":"123"}}`)
		case "/654321":
			fmt.Fprint(w, `{"scheme":null,"bank":{"name":"Example Bank"}}`)
		case "/123456":
			w.WriteHeader(404)
		default:
			w.Header().Set("Retry-After", "600")
			w.WriteHeader(429)
		}
	}))
	defer srv.Close()
	b.urls = map[binSource]string{binNet: srv.URL + "/"}
	if _, err := b.Query([]string{"card45717360"}); err == nil || err.Error() != binUsage || calls != 0 {
		t.Fatal("accepted nonnumeric BIN")
	}
	for _, tc := range []struct {
		data     M
		expected string
	}{
		{M{"prepaid": nil}, "未知"}, {M{"prepaid": false}, "×"}, {M{"prepaid": true}, "✓"},
	} {
		if output, err := normalizeBin(tc.data).format("123456"); err != nil || !strings.Contains(output, "预付卡："+tc.expected) || !strings.Contains(output, "商业卡：未知") {
			t.Errorf("missing flags in %s", output)
		}
	}
	_, err = db.Exec("INSERT INTO bin_cache VALUES(?,?,?)", "45717360", time.Now().Unix(), `{"v":2,"scheme":"old","prepaid":false}`)
	if err != nil {
		t.Fatal(err)
	}
	text, err := b.Query([]string{"4571-736", "0"})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"Visa", "借记", "Platinum", "🇹🇼 台湾（TW）", "新台币", "&lt;b&gt;", "商业卡：✓", "预付卡：✓", "https://example.org", "发卡行电话：123"} {
		if !strings.Contains(text, s) {
			t.Errorf("missing %s: %s", s, text)
		}
	}
	for i := 0; i < 2; i++ {
		text, err := b.Query([]string{"654321"})
		if err != nil || !strings.Contains(text, "品牌：未知") || !strings.Contains(text, "Example Bank") || calls != 2 {
			t.Fatalf("partial BIN response: calls=%d text=%q err=%v", calls, text, err)
		}
	}
	for _, tc := range []struct{ bin, has string }{{"123456", "未收录"}, {"333333", "限流"}, {"444444", "限流"}, {"123456", "未收录"}} {
		_, err := b.Query([]string{tc.bin})
		if err == nil || !strings.Contains(err.Error(), tc.has) {
			t.Fatal(tc, err)
		}
	}
	restarted, err := NewBinLookup(db)
	if err != nil {
		t.Fatal(err)
	}
	restarted.urls = map[binSource]string{binNet: srv.URL + "/"}
	if _, err := restarted.Query([]string{"444444"}); err == nil || !strings.Contains(err.Error(), "限流") || !strings.Contains(err.Error(), "秒后重试") {
		t.Fatal("lost BIN cooldown after restart", err)
	}
	got, err := restarted.Query([]string{"45717360"})
	var until int64
	if err != nil || got != text || calls != 4 || db.QueryRow("SELECT value FROM meta WHERE key='bin_rate_retry'").Scan(&until) != nil || time.Until(time.Unix(until, 0)) < 9*time.Minute {
		t.Fatal(calls, err)
	}
	if _, err := db.Exec("UPDATE bin_cache SET fetched=unixepoch()-86401"); err != nil {
		t.Fatal(err)
	}
	if err = b.Prune(); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow("SELECT count(*) FROM bin_cache").Scan(&n); err != nil || n != 0 {
		t.Fatal(err, n)
	}
}

func TestBINTimeoutDoesNotBlockNextLookup(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/111111":
			// Stall before sending headers.
		case "/222222":
			fmt.Fprint(w, `{"scheme":`)
			w.(http.Flusher).Flush()
		case "/333333":
			fmt.Fprint(w, `{"scheme":"visa"}`)
			return
		default:
			t.Errorf("unexpected request %q", r.URL.Path)
			return
		}
		<-r.Context().Done()
	}))
	defer srv.Close()
	b, err := NewBinLookup(queryToolDB(t))
	if err != nil {
		t.Fatal(err)
	}
	b.urls = map[binSource]string{binNet: srv.URL + "/"}
	b.timeout = 100 * time.Millisecond
	for _, number := range []string{"111111", "222222"} {
		if _, err := b.Query([]string{number}); err == nil || !strings.Contains(err.Error(), "超时") || strings.Contains(err.Error(), number) {
			t.Fatalf("timeout: %v", err)
		}
	}
	b.timeout = time.Second
	if got, err := b.Query([]string{"333333"}); err != nil || !strings.Contains(got, "Visa") {
		t.Fatalf("lookup after timeout: %q, %v", got, err)
	}
}

func TestBINConnectionFailureAndLegacyCooldown(t *testing.T) {
	db := queryToolDB(t)
	b, err := NewBinLookup(db)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	b.urls = map[binSource]string{binNet: srv.URL + "/"}
	if _, err := b.Query([]string{"111111"}); err == nil || !strings.Contains(err.Error(), "无法连接") || strings.Contains(err.Error(), srv.URL) {
		t.Fatalf("connection failure: %v", err)
	}
	if err := b.cooldown(binNet); err != nil {
		t.Fatal("unexpected cooldown", err)
	}
	if err := deferUpstream(db, "bin_retry", time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Query([]string{"111111"}); !errors.Is(err, errBinUnavailable) {
		t.Fatal("ignored existing cooldown", err)
	}
}

func TestBINEmptyUpstreamResultBacksOff(t *testing.T) {
	db := queryToolDB(t)
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		fmt.Fprint(w, `{"bank":{},"scheme":null}`)
	}))
	defer srv.Close()
	for _, number := range []string{"123456", "654321"} {
		b, err := NewBinLookup(db)
		if err != nil {
			t.Fatal(err)
		}
		b.urls = map[binSource]string{binNet: srv.URL + "/"}
		if _, err := b.Query([]string{number}); !errors.Is(err, errBinUnavailable) {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("empty upstream result made %d requests", calls)
	}
}

func TestBINReplyFitsTelegramFromUpstreamAndExistingCache(t *testing.T) {
	db := queryToolDB(t)
	b, err := NewBinLookup(db)
	if err != nil {
		t.Fatal(err)
	}
	large := strings.Repeat("💳", 2300)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/111111" {
			t.Errorf("unexpected lookup for cached BIN %s", r.URL.Path)
		}
		json.NewEncoder(w).Encode(M{"scheme": "visa", "bank": M{"url": large, "name": "Bank & Co"}})
	}))
	defer srv.Close()
	b.urls = map[binSource]string{binNet: srv.URL + "/"}
	raw, err := json.Marshal(binPayload{Version: 3, Scheme: "visa", BankURL: large, BankName: "Bank & Co"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO bin_cache VALUES(?,unixepoch(),?)", "222222", string(raw)); err != nil {
		t.Fatal(err)
	}
	for _, bin := range []string{"111111", "222222"} {
		body, err := b.Query([]string{bin})
		if err != nil || !strings.Contains(body, "Bank &amp; Co") || len(utf16.Encode([]rune(html.UnescapeString(body)))) > 4096 {
			t.Errorf("BIN %s produced an unusable reply (%d bytes): %v", bin, len(body), err)
		}
	}
	var cached binPayload
	var saved string
	if err := db.QueryRow("SELECT payload FROM bin_cache WHERE bin='111111'").Scan(&saved); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(saved), &cached); err != nil || cached.BankURL != "" {
		t.Fatal("cached an oversized or partial issuer URL", err)
	}
}

type menuTestTelegram struct {
	first  bool
	menu   []any
	writes int
}

func (a *menuTestTelegram) Call(method string, p M) (any, error) {
	switch method {
	case "getChatAdministrators":
		if !a.first {
			a.first = true
			return nil, errors.New("temporary")
		}
		return []any{M{"user": M{"id": 12}}, M{"user": M{"id": 10, "is_bot": true}}}, nil
	case "getMyCommands":
		if obj(p["scope"])["type"] == "default" && p["language_code"] == "" {
			return a.menu, nil
		}
		return []any{}, nil
	case "setMyCommands":
		a.menu = list(p["commands"])
		a.writes++
		return true, nil
	}
	return nil, fmt.Errorf("unexpected method %s", method)
}

func TestCommandSyncScopeInheritanceOrderAndRetry(t *testing.T) {
	a := &menuTestTelegram{menu: []any{M{"command": "help", "description": "old"}, M{"command": "old", "description": "old"}}}
	var waited []time.Duration
	checked, updated, err := syncCommandMenus(a, -1, func(d time.Duration) { waited = append(waited, d) })
	if err != nil || checked != 21 || updated != 1 || a.writes != 1 || !reflect.DeepEqual(waited, []time.Duration{time.Second}) {
		t.Fatal(checked, updated, waited, err)
	}
	var commands []string
	for _, m := range a.menu {
		commands = append(commands, str(obj(m)["command"]))
	}
	want := []string{"help", "start", "rate", "bin", "whitelist", "clearwarn"}
	if !reflect.DeepEqual(commands, want) {
		t.Fatalf("commands %v", commands)
	}
	_, updated, err = syncCommandMenus(a, -1, time.Sleep)
	if err != nil || updated != 0 {
		t.Fatal(updated, err)
	}
}
