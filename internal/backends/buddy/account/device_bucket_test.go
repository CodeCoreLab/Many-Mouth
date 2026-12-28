package account

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/egress"
)

func TestDeviceBucketKey(t *testing.T) {
	if got := DeviceBucketKey("", "acct-a", 32); !strings.HasPrefix(got, "default#") {
		t.Fatalf("ungrouped account must use default scope, got %q", got)
	}
	if got := DeviceBucketKey("pool_1", "acct-a", 1); got != "pool:pool_1" {
		t.Fatalf("shards=1 must keep pool scope, got %q", got)
	}
	a := DeviceBucketKey("pool_1", "acct-a", 16)
	if a != DeviceBucketKey("pool_1", "acct-a", 16) {
		t.Fatal("bucket key must be deterministic")
	}
	if !strings.HasPrefix(a, "pool:pool_1#") {
		t.Fatalf("sharded bucket must keep pool scope prefix, got %q", a)
	}
	if DeviceBucketKey("pool_1", "acct-a", 16) == DeviceBucketKey("pool_2", "acct-a", 16) {
		t.Fatal("different pools must not share bucket keys")
	}
}

func TestBuildBucketProfileDeterministicAndDistinct(t *testing.T) {
	nowMs := int64(1_800_000_000_000)
	a1, err := buildBucketProfile("pool:p1#1", nowMs)
	if err != nil {
		t.Fatal(err)
	}
	a2, err := buildBucketProfile("pool:p1#1", nowMs)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a1.bin, a2.bin) || !bytes.Equal(a1.json, a2.json) {
		t.Fatal("same bucket must produce identical profile for same timestamp")
	}
	b, err := buildBucketProfile("pool:p1#2", nowMs)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(a1.bin, b.bin) || bytes.Equal(a1.json, b.json) {
		t.Fatal("different buckets must produce different profiles")
	}
	if a1.hostname != bucketHostnameFor("pool:p1#1") {
		t.Fatalf("hostname mismatch: %q", a1.hostname)
	}
	if a1.hostname == b.hostname {
		t.Fatal("different buckets must not share hostname")
	}

	// JSON 必须是合法设备画像，包含桶主机名且保留产品标识（不转义 &）。
	var js map[string]string
	if err := json.Unmarshal(a1.json, &js); err != nil {
		t.Fatalf("profile json invalid: %v", err)
	}
	if js["1"] != a1.hostname || js["16"] != "1800000000000" {
		t.Fatalf("profile json fields wrong: hostname=%q ts=%q", js["1"], js["16"])
	}
	if js["13"] != "Alma&#&WorkBuddy" || !bytes.Contains(a1.json, []byte("Alma&#&WorkBuddy")) {
		t.Fatalf("profile json product marker must keep raw &: %q", js["13"])
	}

	// 生成的 bin 必须是结构完整、可完整遍历的 Tars 数据。
	r := &tarsReader{b: a1.bin}
	for r.i < len(a1.bin) {
		ty, _, herr := r.head()
		if herr != nil {
			t.Fatalf("profile bin head error at %d: %v", r.i, herr)
		}
		if serr := r.skip(ty); serr != nil {
			t.Fatalf("profile bin skip error at %d: %v", r.i, serr)
		}
	}
	if !bytes.Contains(a1.bin, []byte(a1.hostname)) {
		t.Fatal("profile bin must contain bucket hostname")
	}

	// 模板占位内容不应出现在生成结果里。
	for _, marker := range []string{"user1", "worker_svc", "probe", "Program Files XX", "DESKTOP-0000", "XXXX0000"} {
		if bytes.Contains(a1.bin, []byte(marker)) {
			t.Fatalf("bucket profile contains template marker %q", marker)
		}
		if bytes.Contains(b.bin, []byte(marker)) {
			t.Fatalf("bucket profile contains template marker %q", marker)
		}
	}
}

func TestTuringTokenPerBucketIsolation(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	fetches := map[string]int{}
	src := &turingTokenSource{nowFn: func() time.Time { return now }}
	src.fetchFn = func(_ context.Context, bucket DeviceBucket) (string, *turingFetchError) {
		fetches[bucket.Key]++
		return "v3:" + bucket.Key + strings.Repeat("a", 120), nil
	}
	bucketA := DeviceBucket{Key: "pool:p1#1", PoolID: "p1"}
	bucketB := DeviceBucket{Key: "pool:p1#2", PoolID: "p1"}
	tokA := src.tokenFor(bucketA)
	tokB := src.tokenFor(bucketB)
	if tokA == "" || tokB == "" || tokA == tokB {
		t.Fatalf("different buckets must get different tokens: %q / %q", tokA, tokB)
	}
	if fetches[bucketA.Key] != 1 || fetches[bucketB.Key] != 1 {
		t.Fatalf("each bucket must fetch once: %v", fetches)
	}
	// 桶内再次取令牌命中缓存，不重复签发。
	if got := src.tokenFor(bucketA); got != tokA || fetches[bucketA.Key] != 1 {
		t.Fatalf("bucket cache miss: got=%q fetches=%v", got, fetches)
	}
	// 桶 A 过期刷新不影响桶 B 的缓存。
	refreshA, _ := turingBucketWindows(bucketA.Key)
	refreshB, _ := turingBucketWindows(bucketB.Key)
	if refreshA == refreshB {
		t.Log("bucket jitter happened to collide; isolation check still valid")
	}
	now = now.Add(refreshA + time.Second)
	if got := src.tokenFor(bucketA); got != tokA || fetches[bucketA.Key] != 2 {
		t.Fatalf("bucket A should refresh independently: got=%q fetches=%v", got, fetches)
	}
	if now.Sub(time.Unix(1_800_000_000, 0)) < refreshB {
		if got := src.tokenFor(bucketB); got != tokB || fetches[bucketB.Key] != 1 {
			t.Fatalf("bucket B must stay cached: got=%q fetches=%v", got, fetches)
		}
	}
}

func TestDeviceBucketSharing(t *testing.T) {
	cfg := Config{
		Endpoint: "https://www.example.invalid",
		DeviceID: "global-device",
		DeviceBucketOf: func(accountID string) DeviceBucket {
			if accountID == "acct-c" {
				return DeviceBucket{Key: "pool:p2#3", PoolID: "p2"}
			}
			return DeviceBucket{Key: "pool:p1#1", PoolID: "p1"}
		},
	}
	client := NewClient(cfg, nil)
	fetches := 0
	var fetchedBucket DeviceBucket
	client.tokens.turing = &turingTokenSource{nowFn: time.Now}
	client.tokens.turing.fetchFn = func(_ context.Context, bucket DeviceBucket) (string, *turingFetchError) {
		fetches++
		fetchedBucket = bucket
		return "v3:" + bucket.Key + strings.Repeat("a", 120), nil
	}

	nameA := client.deviceNameForAccount("acct-a")
	nameB := client.deviceNameForAccount("acct-b")
	nameC := client.deviceNameForAccount("acct-c")
	if nameA == "" || nameA != nameB {
		t.Fatalf("accounts in same bucket must share hostname: %q / %q", nameA, nameB)
	}
	if nameA == nameC {
		t.Fatalf("different buckets must not share hostname: %q", nameA)
	}

	ctxA := egress.WithAccount(context.Background(), ProviderID, "acct-a")
	ctxB := egress.WithAccount(context.Background(), ProviderID, "acct-b")
	ctxC := egress.WithAccount(context.Background(), ProviderID, "acct-c")
	tokA := client.deviceToken(ctxA)
	tokB := client.deviceToken(ctxB)
	if tokA == "" || tokA != tokB || fetches != 1 {
		t.Fatalf("same bucket must share one token: %q / %q fetches=%d", tokA, tokB, fetches)
	}
	if fetchedBucket.PoolID != "p1" {
		t.Fatalf("bucket pool id must reach token fetch, got %q", fetchedBucket.PoolID)
	}
	tokC := client.deviceToken(ctxC)
	if tokC == "" || tokC == tokA || fetches != 2 {
		t.Fatalf("different bucket must get its own token: %q fetches=%d", tokC, fetches)
	}
}
