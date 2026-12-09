package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 監査L1回帰: 管理エンドポイント(/admin/*)はループバック接続のみ受け付ける。
// gatewayキーを持つクライアントでもLAN等の非ループバック接続元からは撃てない。
func TestAdminLoopbackGuard(t *testing.T) {
	guard := adminLoopbackGuard(discardLog(t))
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	h := guard(next)

	// ループバック(127.0.0.1 / ::1)は通る
	for _, addr := range []string{"127.0.0.1:55555", "[::1]:5555"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/admin/reload", nil)
		req.RemoteAddr = addr
		h.ServeHTTP(rec, req)
		if rec.Code == http.StatusForbidden {
			t.Fatalf("ループバック(%s)が拒否された: %d", addr, rec.Code)
		}
	}

	// 非ループバック(LAN等)は403
	for _, addr := range []string{"10.1.2.3:5555", "192.168.11.50:40000", "fe80::1:1234"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/admin/reload", nil)
		req.RemoteAddr = addr
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("非ループバック(%s)が許可された: %d (want 403)", addr, rec.Code)
		}
		if body := rec.Body.String(); body == "" || !strings.Contains(body, "localhost") {
			t.Fatalf("403の応答に理由が無い: %q", body)
		}
	}
}
