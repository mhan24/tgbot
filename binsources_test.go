package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func testBinSources(t *testing.T, handler http.HandlerFunc) *BinLookup {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	b, err := NewBinLookup(queryToolDB(t))
	if err != nil {
		t.Fatal(err)
	}
	b.urls = map[binSource]string{
		binIO: srv.URL + "/io/", onlineChecker: srv.URL + "/online?bin=", binNet: srv.URL + "/net/",
	}
	return b
}

func TestBINRotationCacheAndFailover(t *testing.T) {
	var calls []string
	b := testBinSources(t, func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.RequestURI)
		switch r.RequestURI {
		case "/io/415042/":
			fmt.Fprint(w, `{"success":true,"number":{"iin":"415042"},"scheme":"VISA","category":"REWARDS","bank":{"name":"A & B"}}`)
		case "/io/123456/":
			w.Header().Set("Retry-After", "180")
			w.WriteHeader(429)
		case "/online?bin=654321", "/online?bin=123456", "/online?bin=333333":
			fmt.Fprintf(w, `{"bin":%s,"type":"DEBIT","issuer":"Other Bank","brand":"MASTERCARD","category":"PREPAID","alpha2":"US","country":"USA"}`, r.URL.Query().Get("bin"))
		default:
			t.Errorf("unexpected request %q", r.RequestURI)
			w.WriteHeader(500)
		}
	})
	for _, tc := range []struct{ number, want string }{
		{"415042", "A &amp; B"}, {"415042", "Rewards"}, {"654321", "预付卡：✓"}, {"654321", "🇺🇸 USA（US）"}, {"123456", "Other Bank"},
	} {
		got, err := b.Query([]string{tc.number})
		if err != nil || !strings.Contains(got, tc.want) {
			t.Fatalf("lookup %s: %q, %v", tc.number, got, err)
		}
	}
	restarted, err := NewBinLookup(b.db)
	if err != nil {
		t.Fatal(err)
	}
	restarted.urls = b.urls
	if got, err := restarted.Query([]string{"333333"}); err != nil || !strings.Contains(got, "Mastercard") {
		t.Fatal(got, err)
	}
	want := []string{"/io/415042/", "/online?bin=654321", "/io/123456/", "/online?bin=123456", "/online?bin=333333"}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls: %v", calls)
	}
}

func TestBINPreferFullPrefixAndLabelPartial(t *testing.T) {
	b := testBinSources(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.RequestURI {
		case "/online?bin=45717360":
			fmt.Fprint(w, `{"bin":45717360,"issuer":"Exact Bank"}`)
		case "/online?bin=4571736", "/online?bin=45717361":
			fmt.Fprint(w, `{"bin":457173,"issuer":"Prefix Bank"}`)
		case "/net/4571736":
			fmt.Fprint(w, `{"bank":{"name":"Better Match"}}`)
		case "/net/45717361":
			w.WriteHeader(503)
		case "/online?bin=41504299":
			fmt.Fprint(w, `{"bin":999999,"issuer":"Wrong Bank"}`)
		case "/io/415042/":
			fmt.Fprint(w, `{"success":true,"number":{"iin":"415042"},"bank":{"name":"Backup Bank"}}`)
		default:
			t.Errorf("unexpected request %q", r.RequestURI)
			w.WriteHeader(500)
		}
	})
	for _, tc := range []struct {
		number, bank string
		partial      bool
	}{
		{"45717360", "Exact Bank", false}, {"4571736", "Better Match", false},
		{"45717361", "Prefix Bank", true}, {"45717361", "Prefix Bank", true},
		{"41504299", "Backup Bank", true},
	} {
		got, err := b.Query([]string{tc.number})
		if err != nil || !strings.Contains(got, tc.bank) || strings.Contains(got, "仅匹配前 6 位") != tc.partial {
			t.Fatalf("lookup %s: %q, %v", tc.number, got, err)
		}
	}
}

func TestBINMissRequiresAllProviders(t *testing.T) {
	calls := 0
	b := testBinSources(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch r.URL.Path {
		case "/io/123456/", "/io/654321/":
			fmt.Fprint(w, `{"success":false,"reason":"No BIN number was found."}`)
		case "/net/654321":
			w.WriteHeader(502)
		default:
			w.WriteHeader(404)
		}
	})
	for range 2 {
		if _, err := b.Query([]string{"123456"}); err == nil || !strings.Contains(err.Error(), "未收录") || calls != 3 {
			t.Fatalf("definitive miss: %v, %d calls", err, calls)
		}
	}
	if _, err := b.Query([]string{"654321"}); err == nil || strings.Contains(err.Error(), "未收录") {
		t.Fatal("upstream failure treated as miss", err)
	}
	var n int
	if err := b.db.QueryRow("SELECT count(*) FROM bin_cache WHERE bin='654321'").Scan(&n); err != nil || n != 0 {
		t.Fatal("cached transient failure", n, err)
	}
}
