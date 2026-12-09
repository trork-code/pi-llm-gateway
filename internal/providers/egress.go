// 上流egress制御: provider adapterが接続できる先を、設定済みbase_urlのドメインに限定する。
// config改ざん・設定ドリフト・DNS乗っ取り等で実APIキーが意図しないサーバーに
// 送信されるのを防ぐ(鍵の持ち出し経路の遮断)。
package providers

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

var (
	egressMu      sync.RWMutex
	egressAllow   map[string]struct{} // 許可ホスト(小文字、ポートなし)
	egressEnabled bool
)

// SetEgressAllowlist は上流接続を許可するホスト一覧を設定する(ドメイン許可リスト)。
// 以後、provider adapterが作るhttp.Clientの上流接続はこの一覧のホストに限定される。
// hostsが空の場合はegress制御を無効化する。
func SetEgressAllowlist(hosts []string) error {
	m := make(map[string]struct{}, len(hosts))
	for _, h := range hosts {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" {
			return errors.New("egress allowlistに空のホストがあります")
		}
		m[h] = struct{}{}
	}
	egressMu.Lock()
	defer egressMu.Unlock()
	egressAllow = m
	egressEnabled = len(m) > 0
	return nil
}

// upstreamTimeouts は監査L3対応の上流タイムアウト群。
// 応答全体のTimeoutは設定しない(LLMのstreamは長時間に及ぶため接続切断してしまう)。
// dial/TLS/応答ヘッダまでのタイムアウトで「ハングした上流」を検知する。
const (
	upstreamDialTimeout   = 10 * time.Second
	upstreamTLSHandshake  = 10 * time.Second
	upstreamHeaderTimeout = 30 * time.Second
	upstreamIdleConnTTL   = 90 * time.Second
)

// upstreamTransport は共通のトランスポート(タイムアウト付き)。
func upstreamTransport(dialer func(ctx context.Context, network, addr string) (net.Conn, error)) *http.Transport {
	t := &http.Transport{
		DialContext:           dialer,
		TLSHandshakeTimeout:   upstreamTLSHandshake,
		ResponseHeaderTimeout: upstreamHeaderTimeout,
		IdleConnTimeout:       upstreamIdleConnTTL,
		MaxIdleConnsPerHost:   8,
	}
	return t
}

// guardedHTTPClient はegress制御が有効ならガード付きTransportを持つクライアントを、
// 無効なら素のTransportを持つクライアントを返す(いずれもタイムアウト付き: 監査L3)。
func guardedHTTPClient() *http.Client {
	egressMu.RLock()
	defer egressMu.RUnlock()
	if !egressEnabled {
		return &http.Client{Transport: upstreamTransport(nil)}
	}
	allow := make(map[string]struct{}, len(egressAllow))
	for k, v := range egressAllow {
		allow[k] = v
	}
	d := &guardedDialer{allow: allow}
	return &http.Client{Transport: upstreamTransport(d.DialContext)}
}

// guardedDialer はダイヤル先のホストが許可リストに含まれるかを検証する。
// http.Clientがリダイレクトを辿る場合も毎回この検証を通る。
type guardedDialer struct {
	allow map[string]struct{}
}

func (g *guardedDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("egress: 不正なアドレス %q: %w", addr, err)
	}
	host = strings.ToLower(host)
	if _, ok := g.allow[host]; !ok {
		return nil, fmt.Errorf("egress: 許可リストにない上流ホスト %q への接続を拒否しました", host)
	}
	var d net.Dialer
	d.Timeout = upstreamDialTimeout
	return d.DialContext(ctx, network, addr)
}
