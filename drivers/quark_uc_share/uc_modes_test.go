package quark_uc_share

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
)

// An in-process upstream records the actual API/CDN requests, with distinct
// anonymous/account stokens and fid tokens. No account, network or save is used.
type ucModeUpstream struct {
	t              *testing.T
	downloads      []string
	apiCookies     []string
	ranges         []string
	firstFailure   string
	issuePUGS      bool
	anonymousFails bool
	metadataFails  bool
	accountFails   bool
	expired        bool
	expireFirst    bool
	cancel         context.CancelFunc
	cancelAt       string
	cancelDownload int
	requests       int
	tokenVersions  map[string]int
	tokenErrors    map[int]string
	tokenErrorHTTP bool
}

func ucModeJSON(value any) *http.Response {
	payload, _ := json.Marshal(value)
	return &http.Response{
		StatusCode: 200, Header: make(http.Header),
		Body: io.NopCloser(strings.NewReader(string(payload))),
	}
}

func (u *ucModeUpstream) Do(r *http.Request) (*http.Response, error) {
	u.requests++
	if r.Context().Err() != nil {
		u.t.Error("started an upstream request after cancellation")
		return nil, r.Context().Err()
	}
	path := r.URL.Path
	if u.cancel != nil && (path == u.cancelAt ||
		path == "/file/download" && u.cancelDownload == len(u.downloads)+1) {
		u.cancel()
		return nil, context.Canceled
	}
	if strings.HasPrefix(path, "/cdn/") {
		if r.Header.Get("Cookie") != "" || r.Header.Get("User-Agent") != ucUnlimitedUserAgent ||
			r.Header.Get("Referer") != r.URL.String()+"\\ " || r.Header.Get("Accept-Encoding") != "identity" {
			u.t.Error("UC CDN headers violated the no-cookie desktop contract")
		}
		u.ranges = append(u.ranges, r.Header.Get("Range"))
		if u.expired || (u.firstFailure == "probe" && path == "/cdn/1") ||
			(u.expireFirst && path == "/cdn/1" && r.Header.Get("Range") != "bytes=0-0") {
			return &http.Response{StatusCode: 403, Header: make(http.Header), Body: http.NoBody}, nil
		}
		var start, end int
		fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end)
		total := len(ucUnlimitedTestContent)
		if u.firstFailure == "total" && path == "/cdn/1" {
			total++
		}
		return &http.Response{
			StatusCode: 206, ContentLength: int64(end - start + 1),
			Header: http.Header{"Content-Range": {fmt.Sprintf("bytes %d-%d/%d", start, end, total)}},
			Body:   io.NopCloser(strings.NewReader(string(ucUnlimitedTestContent[start : end+1]))),
		}, nil
	}
	if r.URL.Query().Get("pr") != "UCBrowser" || r.Header.Get("User-Agent") != ucUnlimitedUserAgent {
		u.t.Error("wrong UC API client identity")
	}
	cookie := r.Header.Get("Cookie")
	u.apiCookies = append(u.apiCookies, cookie)
	identity := "anonymous"
	if strings.Contains(cookie, "__uid=") {
		identity = "account-" + r.URL.Query().Get("ut")
		if r.URL.Query().Get("fr") != "pc" || r.URL.Query().Get("sys") != "win32" ||
			r.URL.Query().Get("ve") != "1.8.6" || r.URL.Query().Get("ut") == "" || strings.Contains(cookie, "__pugs") {
			u.t.Error("account request lost CK/ut/sys/ve or reused anonymous Cookie")
		}
	} else if r.URL.Query().Get("ut") != "" || r.URL.Query().Get("sys") != "" || r.URL.Query().Get("ve") != "" {
		u.t.Error("anonymous request used account parameters")
	}
	var body map[string]any
	if r.Body != nil {
		json.NewDecoder(r.Body).Decode(&body)
	}
	switch path {
	case "/share/sharepage/token":
		if identity == "anonymous" && (cookie != "" || r.URL.Query().Get("fr") != "pc") {
			u.t.Error("anonymous token request must use PC without Cookie")
		}
		if u.metadataFails && identity == "anonymous" {
			return ucModeJSON(map[string]any{"status": 401, "code": 31001}), nil
		}
		if u.tokenVersions == nil {
			u.tokenVersions = make(map[string]int)
		}
		u.tokenVersions[identity]++
		response := ucModeJSON(map[string]any{"data": map[string]any{
			"stoken": fmt.Sprintf("%s-stoken-%d", identity, u.tokenVersions[identity]),
		}})
		// Anonymous token cookies are deliberately unusable for download.
		response.Header.Add("Set-Cookie", "__sdid=anonymous-device")
		response.Header.Add("Set-Cookie", "__puus="+identity+"-lease")
		return response, nil
	case "/share/sharepage/detail":
		if r.URL.Query().Get("stoken") != fmt.Sprintf("%s-stoken-%d", identity, u.tokenVersions[identity]) {
			u.t.Error("detail used another API identity's stoken")
		}
		if identity == "anonymous" && (cookie != "" || r.URL.Query().Get("fr") != "pc") {
			u.t.Error("anonymous detail request must use PC without Cookie")
		}
		return ucModeJSON(map[string]any{
			"data": map[string]any{"list": []map[string]any{{
				"fid": "fid", "share_fid_token": fmt.Sprintf("%s-fidtoken-%d", identity, u.tokenVersions[identity]), "pdir_fid": "parent",
				"file": true, "file_type": 1, "size": len(ucUnlimitedTestContent),
			}}}, "metadata": map[string]int{"_total": 1},
		}), nil
	case "/file/download":
		method := "cookie"
		if identity == "anonymous" {
			method = "anonymous"
			if cookie != "" {
				method = "pugs"
				if cookie != "__pugs=anonymous-lease" {
					u.t.Error("anonymous retry sent a Cookie other than issued __pugs")
				}
			}
			if r.URL.Query().Get("fr") != "wechat" {
				u.t.Error("anonymous download did not use wechat")
			}
		}
		u.downloads = append(u.downloads, method)
		if body["stoken"] != fmt.Sprintf("%s-stoken-%d", identity, u.tokenVersions[identity]) {
			u.t.Error("download used another API identity's stoken")
		}
		fid := body["fids_token"].([]any)[0]
		if fid != fmt.Sprintf("%s-fidtoken-%d", identity, u.tokenVersions[identity]) && !(method == "cookie" && fid == "original") {
			u.t.Error("download used another API identity's fid token")
		}
		if u.tokenVersions[identity] > 1 && fid == "original" {
			u.t.Error("token refresh reused the expired fid token")
		}
		size := len(ucUnlimitedTestContent)
		if u.firstFailure == "size" && len(u.downloads) == 1 {
			size = 3
		}
		response := ucModeJSON(map[string]any{"data": []map[string]any{{
			"download_url": "https://cdn.example/cdn/" + strconv.Itoa(len(u.downloads)), "size": size,
		}}})
		if (identity == "anonymous" && (u.anonymousFails || u.firstFailure == "api" && method == "anonymous")) ||
			(identity != "anonymous" && u.accountFails) {
			response = ucModeJSON(map[string]any{"status": 401, "code": 31001})
			response.StatusCode = 401
		}
		if message := u.tokenErrors[len(u.downloads)]; message != "" {
			response = ucModeJSON(map[string]any{"status": 401, "code": 50000, "message": message})
			if u.tokenErrorHTTP {
				response.StatusCode = 401
			}
		}
		if identity == "anonymous" && u.issuePUGS {
			response.Header.Add("Set-Cookie", "__pugs=anonymous-lease")
		}
		return response, nil
	default:
		u.t.Errorf("unexpected API (including save): %s", path)
		return nil, errors.New("unexpected API")
	}
}

func TestUCLinkModesAttemptMatrix(t *testing.T) {
	for _, test := range []struct {
		name, mode, failure                           string
		pugs, anonymousFails, noAccount, accountFails bool
		want                                          []string
		wantError                                     bool
	}{
		{name: "default-no-account", noAccount: true, want: []string{"anonymous"}},
		{name: "auto-ignores-account-on-success", mode: "auto", want: []string{"anonymous"}},
		{name: "anonymous-ignores-account", mode: "anonymous", want: []string{"anonymous"}},
		{name: "pugs-after-api", mode: "auto", failure: "api", pugs: true, want: []string{"anonymous", "pugs"}},
		{name: "pugs-after-probe", mode: "auto", failure: "probe", pugs: true, want: []string{"anonymous", "pugs"}},
		{name: "pugs-after-size", mode: "auto", failure: "size", pugs: true, want: []string{"anonymous", "pugs"}},
		{name: "pugs-after-range-total", mode: "auto", failure: "total", pugs: true, want: []string{"anonymous", "pugs"}},
		{name: "auto-account-last", mode: "auto", pugs: true, anonymousFails: true, want: []string{"anonymous", "pugs", "cookie"}},
		{name: "auto-no-pugs", mode: "auto", anonymousFails: true, want: []string{"anonymous", "cookie"}},
		{name: "anonymous-no-account-fallback", mode: "anonymous", pugs: true, anonymousFails: true, want: []string{"anonymous", "pugs"}, wantError: true},
		{name: "auto-missing-account", mode: "auto", anonymousFails: true, noAccount: true, want: []string{"anonymous"}, wantError: true},
		{name: "auto-all-fail", mode: "auto", pugs: true, anonymousFails: true, accountFails: true, want: []string{"anonymous", "pugs", "cookie"}, wantError: true},
		{name: "cookie-only", mode: "cookie", want: []string{"cookie"}},
		{name: "cookie-missing-account", mode: "cookie", noAccount: true, wantError: true},
		{name: "invalid-mode", mode: "invalid", wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			u := &ucModeUpstream{t: t, firstFailure: test.failure, issuePUGS: test.pugs,
				anonymousFails: test.anonymousFails, accountFails: test.accountFails}
			keeper := newUCUnlimitedLeaseKeeper(u, "https://api.example")
			d := ucUnlimitedTestDriver(80, "share-modes")
			d.UCLinkMode = test.mode
			if test.noAccount {
				d.APICookie = ""
			}
			fallback := func(context.Context) (*model.Link, error) {
				t.Error("UC invoked traditional fallback")
				return nil, errors.New("forbidden")
			}
			link, err := keeper.Resolve(context.Background(), d, ucUnlimitedTestFile(), fallback, true)
			if (err != nil) != test.wantError {
				t.Fatalf("error=%v wantError=%v", err, test.wantError)
			}
			if !reflect.DeepEqual(u.downloads, test.want) {
				t.Fatalf("attempts=%v want=%v", u.downloads, test.want)
			}
			if !test.wantError {
				if link.Header.Get("Cookie") != "" || link.Header.Get("Referer") != link.URL+"\\ " {
					t.Fatal("unsafe RAW headers")
				}
				body, err := link.RangeReader.RangeRead(context.Background(), http_range.Range{Start: 4, Length: 6})
				if err != nil {
					t.Fatal(err)
				}
				got, _ := io.ReadAll(body)
				body.Close()
				if string(got) != "456789" {
					t.Fatalf("range=%q", got)
				}
			}
		})
	}
}

func TestUCLinkModesCancellationStopsAttempts(t *testing.T) {
	for _, path := range []string{"before", "/share/sharepage/token", "/share/sharepage/detail", "/file/download", "/cdn/1"} {
		t.Run(path, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			u := &ucModeUpstream{t: t, issuePUGS: true, cancel: cancel, cancelAt: path}
			if path == "before" {
				cancel()
			}
			keeper := newUCUnlimitedLeaseKeeper(u, "https://api.example")
			d := ucUnlimitedTestDriver(81, "share-cancel")
			d.UCLinkMode = "auto"
			_, err := keeper.Resolve(ctx, d, ucUnlimitedTestFile(), nil, false)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("error=%v", err)
			}
			if len(u.downloads) > 1 {
				t.Fatalf("attempts after cancel: %v", u.downloads)
			}
			if path == "before" && u.requests != 0 {
				t.Fatal("canceled context made a request")
			}
		})
	}
}

func TestUCLinkModesCancellationDuringRetry(t *testing.T) {
	for _, attempt := range []int{2, 3} {
		t.Run(strconv.Itoa(attempt), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			u := &ucModeUpstream{t: t, issuePUGS: true, anonymousFails: true,
				cancel: cancel, cancelDownload: attempt}
			keeper := newUCUnlimitedLeaseKeeper(u, "https://api.example")
			d := ucUnlimitedTestDriver(85, "share-cancel-retry")
			d.UCLinkMode = "auto"
			_, err := keeper.Resolve(ctx, d, ucUnlimitedTestFile(), nil, false)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("error=%v", err)
			}
			if len(u.downloads) != attempt-1 {
				t.Fatalf("attempts after cancel: %v", u.downloads)
			}
		})
	}
}

func TestUCLinkModesExpiredURLReplaysExactRange(t *testing.T) {
	for _, mode := range []string{"anonymous", "auto"} {
		t.Run(mode, func(t *testing.T) {
			u := &ucModeUpstream{t: t, expireFirst: true}
			keeper := newUCUnlimitedLeaseKeeper(u, "https://api.example")
			d := ucUnlimitedTestDriver(86, "share-expired")
			d.UCLinkMode = mode
			link, err := keeper.Resolve(context.Background(), d, ucUnlimitedTestFile(), nil, false)
			if err != nil {
				t.Fatal(err)
			}
			body, err := link.RangeReader.RangeRead(context.Background(), http_range.Range{Start: 10, Length: 7})
			if err != nil {
				t.Fatal(err)
			}
			got, _ := io.ReadAll(body)
			body.Close()
			if string(got) != "abcdefg" || !reflect.DeepEqual(u.ranges,
				[]string{"bytes=0-0", "bytes=10-16", "bytes=0-0", "bytes=10-16"}) {
				t.Fatalf("replay=%q ranges=%v", got, u.ranges)
			}
			if !reflect.DeepEqual(u.downloads, []string{"anonymous", "anonymous"}) {
				t.Fatal(u.downloads)
			}
		})
	}
}

func TestUCLinkModesCacheAndRefreshIsolation(t *testing.T) {
	u := &ucModeUpstream{t: t}
	keeper := newUCUnlimitedLeaseKeeper(u, "https://api.example")
	d := ucUnlimitedTestDriver(82, "share-cache")
	d.UCLinkMode = "anonymous"
	first, err := keeper.Resolve(context.Background(), d, ucUnlimitedTestFile(), nil, true)
	if err != nil {
		t.Fatal(err)
	}
	d.UCLinkMode = "cookie"
	second, err := keeper.Resolve(context.Background(), d, ucUnlimitedTestFile(), nil, true)
	if err != nil {
		t.Fatal(err)
	}
	d.APICookie = "__uid=changed; __sdid=changed-device; __puus=changed-lease"
	third, err := keeper.Resolve(context.Background(), d, ucUnlimitedTestFile(), nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if first.URL == second.URL || second.URL == third.URL {
		t.Fatal("mode/credential change reused a URL")
	}
	// Re-resolving the unchanged mode/credential reuses its own generation.
	if _, err := keeper.Resolve(context.Background(), d, ucUnlimitedTestFile(), nil, true); err != nil {
		t.Fatal(err)
	}
	if len(u.downloads) != 3 {
		t.Fatalf("unexpected cache requests: %v", u.downloads)
	}
	// Force expiration of both old leases; each must refresh with its old mode/CK.
	for _, link := range []*model.Link{first, second} {
		lease := link.RangeReader.(*ucUnlimitedRangeReader).lease
		lease.mu.Lock()
		lease.snapshot.refreshAt = time.Now().Add(-time.Hour)
		lease.mu.Unlock()
		body, err := link.RangeReader.RangeRead(context.Background(), http_range.Range{Start: 10, Length: 7})
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(body)
		body.Close()
		if string(got) != "abcdefg" {
			t.Fatalf("refresh changed range: %q", got)
		}
	}
	if !reflect.DeepEqual(u.downloads, []string{"anonymous", "cookie", "cookie", "anonymous", "cookie"}) {
		t.Fatal(u.downloads)
	}
	for _, cookie := range u.apiCookies {
		if strings.Contains(cookie, "changed-device") && strings.Contains(cookie, "account-mv-uc-machine-code") {
			t.Fatal("new credentials reused the old account API lease Cookie")
		}
	}
}

func TestUCLinkModesStreamingNeverSaves(t *testing.T) {
	u := &ucModeUpstream{t: t, issuePUGS: true}
	keeper := newUCUnlimitedLeaseKeeper(u, "https://api.example")
	d := ucUnlimitedTestDriver(83, "share-stream")
	d.UCLinkMode = "auto"
	link, err := keeper.Resolve(context.Background(), d, ucUnlimitedTestFile(), func(context.Context) (*model.Link, error) {
		t.Error("stream invoked save fallback")
		return nil, errors.New("forbidden")
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	u.expired, u.anonymousFails, u.accountFails = true, true, true
	_, err = link.RangeReader.RangeRead(context.Background(), http_range.Range{Start: 10, Length: 7})
	if err == nil {
		t.Fatal("failed stream accepted")
	}
	if !reflect.DeepEqual(u.downloads, []string{"anonymous", "anonymous", "pugs", "cookie"}) {
		t.Fatal(u.downloads)
	}
}

func TestUCLinkModesAutoMetadataFallback(t *testing.T) {
	u := &ucModeUpstream{t: t, metadataFails: true}
	keeper := newUCUnlimitedLeaseKeeper(u, "https://api.example")
	d := ucUnlimitedTestDriver(84, "share-list")
	d.UCLinkMode = "auto"
	if err := keeper.ValidateShare(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	items, err := keeper.ListFiles(context.Background(), d, "0")
	if err != nil || len(items) != 1 {
		t.Fatalf("list=%v err=%v", items, err)
	}
	if _, err := keeper.Resolve(context.Background(), d, ucUnlimitedTestFile(), nil, true); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(u.downloads, []string{"cookie"}) {
		t.Fatal(u.downloads)
	}
}

func TestUCLinkModesTokenRefreshIsBounded(t *testing.T) {
	for _, test := range []struct {
		name, mode, firstFailure               string
		pugs, anonymousFails, wantError        bool
		errors                                 map[int]string
		want                                   []string
		wantAnonymousTokens, wantAccountTokens int
	}{
		{name: "anonymous-refresh-without-pugs", mode: "anonymous",
			errors: map[int]string{1: "分享的stoken过期"}, want: []string{"anonymous", "anonymous"}, wantAnonymousTokens: 2},
		{name: "refresh-and-advance-to-pugs", mode: "auto", pugs: true,
			errors: map[int]string{1: "share_fid_token invalid"}, want: []string{"anonymous", "pugs"}, wantAnonymousTokens: 2},
		{name: "pugs-token-repair-stays-on-pugs", mode: "auto", pugs: true, firstFailure: "api",
			errors: map[int]string{2: "fid token expired"}, want: []string{"anonymous", "pugs", "pugs"}, wantAnonymousTokens: 2},
		{name: "persistent-token-failure-moves-to-ck-once", mode: "auto", pugs: true,
			errors: map[int]string{1: "stoken过期", 2: "stoken过期", 3: "stoken过期"},
			want:   []string{"anonymous", "pugs", "cookie", "cookie"}, wantAnonymousTokens: 2, wantAccountTokens: 2},
		{name: "forced-anonymous-stops-after-one-repair", mode: "anonymous",
			errors: map[int]string{1: "stoken invalid", 2: "stoken invalid"}, wantError: true,
			want: []string{"anonymous", "anonymous"}, wantAnonymousTokens: 2},
		{name: "fresh-auto-account-can-repair", mode: "auto", anonymousFails: true,
			errors: map[int]string{2: "fid_token失效"}, want: []string{"anonymous", "cookie", "cookie"},
			wantAnonymousTokens: 1, wantAccountTokens: 2},
		{name: "cookie-repair-is-not-duplicated", mode: "cookie", wantError: true,
			errors: map[int]string{1: "stoken expired", 2: "stoken expired"}, want: []string{"cookie", "cookie"}, wantAccountTokens: 2},
		{name: "generic-401-does-not-refresh", mode: "auto", anonymousFails: true,
			want: []string{"anonymous", "cookie"}, wantAnonymousTokens: 1, wantAccountTokens: 1},
		{name: "account-token-error-does-not-refresh-share", mode: "auto",
			errors: map[int]string{1: "access_token expired"}, want: []string{"anonymous", "cookie"}, wantAnonymousTokens: 1, wantAccountTokens: 1},
	} {
		for _, httpError := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/http=%v", test.name, httpError), func(t *testing.T) {
				u := &ucModeUpstream{t: t, issuePUGS: test.pugs, firstFailure: test.firstFailure,
					anonymousFails: test.anonymousFails, tokenErrors: test.errors, tokenErrorHTTP: httpError}
				keeper := newUCUnlimitedLeaseKeeper(u, "https://api.example")
				d := ucUnlimitedTestDriver(87, "share-token-refresh")
				d.UCLinkMode = test.mode
				_, err := keeper.Resolve(context.Background(), d, ucUnlimitedTestFile(), nil, false)
				if (err != nil) != test.wantError {
					t.Fatalf("error=%v wantError=%v", err, test.wantError)
				}
				if !reflect.DeepEqual(u.downloads, test.want) {
					t.Fatalf("attempts=%v want=%v", u.downloads, test.want)
				}
				if u.tokenVersions["anonymous"] != test.wantAnonymousTokens ||
					u.tokenVersions["account-mv-uc-machine-code"] != test.wantAccountTokens {
					t.Fatalf("unexpected token refresh count: %v", u.tokenVersions)
				}
			})
		}
	}
}
