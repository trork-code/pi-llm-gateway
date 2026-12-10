// 認証失敗のレート制限: gatewayキーの総当たりを阻止する。
// IPごとに失敗回数を記録し、しきい値を超えたら429で拒否する。
package auth

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// failureTracker はクライアントIPごとの認証失敗履歴。
// 監査L2: エントリ数に上限(maxTracks)を設け、超過時は最古の記録を追い出す(LRU相当)。
// さらに一定件数ごとの record で期限切れIPを全掃除する(タイマーを掛けない簡易実装:
// 攻撃下のrecord自体が掃除を駆動する。非攻撃時はエントリ自体がほぼ無い)。
type failureTracker struct {
	mu       sync.Mutex
	failures map[string][]time.Time
	max      int
	window   time.Duration
	lastSeq  atomic.Int64 // record回数(掃除トリガの閾値判定用)
}

// maxTracks は追跡IP数の上限(監査L2: 無限成長の防止)。
const maxTracks = 4096

// sweepEveryRecords は全掃除を走らせるrecord間隔。
const sweepEveryRecords = 512

func newFailureTracker(max int, window time.Duration) *failureTracker {
	return &failureTracker{failures: map[string][]time.Time{}, max: max, window: window}
}

// record は失敗を1件記録する(ウィンドウ外の古い記録を整理)。
func (f *failureTracker) record(ip string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	cutoff := now.Add(-f.window)
	var keep []time.Time
	for _, t := range f.failures[ip] {
		if t.After(cutoff) {
			keep = append(keep, t)
		}
	}
	keep = append(keep, now)
	f.failures[ip] = keep
	// 監査L2: エントリ数の上限。maxTracks超過時は最古の記録(最終記録が古い順)を追い出す
	if len(f.failures) > maxTracks {
		type entry struct {
			ip     string
			lastTs time.Time
		}
		entries := make([]entry, 0, len(f.failures))
		for k, ts := range f.failures {
			var last time.Time
			if len(ts) > 0 {
				last = ts[len(ts)-1]
			}
			entries = append(entries, entry{ip: k, lastTs: last})
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].lastTs.Before(entries[j].lastTs) })
		for _, e := range entries[:len(entries)-maxTracks] {
			delete(f.failures, e.ip)
		}
	}
	// 定期全掃除: sweepEveryRecords件ごとに期限切れのIPを一括削除(監査L2)
	if seq := f.lastSeq.Add(1); seq%sweepEveryRecords == 0 {
		for k, ts := range f.failures {
			if len(ts) == 0 || ts[len(ts)-1].Before(cutoff) {
				delete(f.failures, k)
			}
		}
	}
}

// count は直近のウィンドウ内の失敗回数を返す。
func (f *failureTracker) count(ip string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	cutoff := time.Now().Add(-f.window)
	n := 0
	for _, t := range f.failures[ip] {
		if t.After(cutoff) {
			n++
		}
	}
	return n
}

// clientIP はリクエスト元IPを取り出す。TCP 接続元(RemoteAddr)のみを信用する
// (監査H2: chi RealIP は廃止。X-Real-IP等の偽装可能ヘッダーは接続元として使わない)。
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// HashVerifier はドーマントCOLD用のキー照合器(監査M1)。
// 復号済み鍵の平文ではなくSHA-256ハッシュの集合だけを保持し、認証済みリクエスト
// のみを後続(gateのwarm)に通す。定数時間比較は平文版(matchAny)と同一。
// 空の集合は「誰も通さない」を意味する(ハッシュが入手できない環境のfail-closed)。
type HashVerifier struct {
	mu     sync.RWMutex
	hashes [][32]byte
}

// NewHashVerifier は平文キー一覧から検証器を構築する(warm後の獲得用)。
// 呼び出し後に入力を保持しない(内部で即ハッシュ化)。
func NewHashVerifier(keys []string) *HashVerifier {
	v := &HashVerifier{}
	v.Set(keys)
	return v
}

// NewHashVerifierFromHashes は既に計算済みのハッシュ(16進64文字)から検証器を
// 構築する(setup.json由来、監査M1)。入力はそのまま信じて保存する(再ハッシュしない)。
// 形式不正(長さ・16進)の要素は無視する(fail-closed: 少なくとも1つ有効なら動作)。
func NewHashVerifierFromHashes(hashes []string) *HashVerifier {
	v := &HashVerifier{}
	seen := map[[32]byte]bool{}
	var hs [][32]byte
	for _, h := range hashes {
		if len(h) != 64 {
			continue // 16進64文字以外は不正(無視)
		}
		b, err := hex.DecodeString(h)
		if err != nil {
			continue
		}
		var hb [32]byte
		copy(hb[:], b)
		if !seen[hb] {
			seen[hb] = true
			hs = append(hs, hb)
		}
	}
	v.mu.Lock()
	v.hashes = hs
	v.mu.Unlock()
	return v
}

// Set は検証器のハッシュ集合を差し替える(sync.Onceの初回warm後の獲得・reload後の
// 再構成に使用)。
func (v *HashVerifier) Set(keys []string) {
	seen := map[[32]byte]bool{}
	var hs [][32]byte
	for _, k := range keys {
		if k == "" {
			continue
		}
		h := sha256.Sum256([]byte(k))
		if !seen[h] {
			seen[h] = true
			hs = append(hs, h)
		}
	}
	v.mu.Lock()
	v.hashes = hs
	v.mu.Unlock()
}

// Empty は検証集合が空か(=COLD認証が効いていない状態)。
func (v *HashVerifier) Empty() bool {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return len(v.hashes) == 0
}

// Match は提示キーが検証集合に含まれるか(定数時間)。
func (v *HashVerifier) Match(key string) bool {
	presented := sha256.Sum256([]byte(key))
	v.mu.RLock()
	defer v.mu.RUnlock()
	ok := false
	for _, h := range v.hashes {
		// 全要素と必ず比較(タイミング均一化)
		if subtle.ConstantTimeCompare(presented[:], h[:]) == 1 {
			ok = true
		}
	}
	return ok
}
