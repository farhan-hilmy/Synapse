package ingest

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"synapse/internal/connection"
)

// Svix's published example (docs.svix.com, "Verifying payloads manually").
const (
	svixSecret = "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"
	svixID     = "msg_p5jXN8AQM9LWM0D4loKWxJek"
	svixTS     = "1614265330"
	svixBody   = `{"test": 2432232314}`
	svixSig    = "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE="
)

var svixNow = time.Unix(1614265330, 0)

func svixHeaders(id, ts, sig string) http.Header {
	h := http.Header{}
	if id != "" {
		h.Set("svix-id", id)
	}
	if ts != "" {
		h.Set("svix-timestamp", ts)
	}
	if sig != "" {
		h.Set("svix-signature", sig)
	}
	return h
}

// svixSign signs like a Svix sender, for timestamps other than the example's.
func svixSign(secret, id, ts, body string) string {
	key, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + ts + "." + body))
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func TestVerifySvixPublishedExample(t *testing.T) {
	if got := svixSign(svixSecret, svixID, svixTS, svixBody); got != svixSig {
		t.Fatalf("signing the example gives %s, Svix says %s", got, svixSig)
	}
	if !verifySvix(svixSecret, svixHeaders(svixID, svixTS, svixSig), []byte(svixBody), svixNow) {
		t.Fatal("Svix's example doesn't verify")
	}
}

func TestVerifySvixRejects(t *testing.T) {
	other := "whsec_" + base64.StdEncoding.EncodeToString([]byte("another-secret-0123456789"))
	cases := map[string]struct {
		h    http.Header
		body string
		now  time.Time
	}{
		"wrong secret":    {svixHeaders(svixID, svixTS, svixSign(other, svixID, svixTS, svixBody)), svixBody, svixNow},
		"changed body":    {svixHeaders(svixID, svixTS, svixSig), `{"test": 2432232315}`, svixNow},
		"changed id":      {svixHeaders("msg_other", svixTS, svixSig), svixBody, svixNow},
		"no id":           {svixHeaders("", svixTS, svixSig), svixBody, svixNow},
		"no timestamp":    {svixHeaders(svixID, "", svixSig), svixBody, svixNow},
		"no signature":    {svixHeaders(svixID, svixTS, ""), svixBody, svixNow},
		"bad timestamp":   {svixHeaders(svixID, "yesterday", svixSig), svixBody, svixNow},
		"too old":         {svixHeaders(svixID, svixTS, svixSig), svixBody, svixNow.Add(SvixTolerance + time.Second)},
		"from the future": {svixHeaders(svixID, svixTS, svixSig), svixBody, svixNow.Add(-SvixTolerance - time.Second)},
		"other version":   {svixHeaders(svixID, svixTS, strings.Replace(svixSig, "v1,", "v2,", 1)), svixBody, svixNow},
		"not base64":      {svixHeaders(svixID, svixTS, "v1,!!!"), svixBody, svixNow},
		"bare signature":  {svixHeaders(svixID, svixTS, strings.TrimPrefix(svixSig, "v1,")), svixBody, svixNow},
	}
	for name, c := range cases {
		if verifySvix(svixSecret, c.h, []byte(c.body), c.now) {
			t.Errorf("%s: accepted", name)
		}
	}
	// Just inside the window, either way, is fine.
	for _, now := range []time.Time{svixNow.Add(SvixTolerance), svixNow.Add(-SvixTolerance)} {
		if !verifySvix(svixSecret, svixHeaders(svixID, svixTS, svixSig), []byte(svixBody), now) {
			t.Errorf("rejected at %v from the timestamp", now.Sub(svixNow))
		}
	}
}

// During a secret rotation Svix sends one signature per secret; one valid one is enough.
func TestVerifySvixSeveralSignatures(t *testing.T) {
	old := "whsec_" + base64.StdEncoding.EncodeToString([]byte("the-old-secret-0123456789"))
	h := svixHeaders(svixID, svixTS, "v1,bm90IGl0 "+svixSign(old, svixID, svixTS, svixBody)+" "+svixSig)
	if !verifySvix(svixSecret, h, []byte(svixBody), svixNow) {
		t.Fatal("one valid signature among several should verify")
	}
	h = svixHeaders(svixID, svixTS, "v1,bm90IGl0 "+svixSign(old, svixID, svixTS, svixBody))
	if verifySvix(svixSecret, h, []byte(svixBody), svixNow) {
		t.Fatal("no valid signature among several must not verify")
	}
}

func TestVerifyWebhookSvixUsesTheClock(t *testing.T) {
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	r, _ := http.NewRequest("POST", "/", nil)
	r.Header = svixHeaders(svixID, ts, svixSign(svixSecret, svixID, ts, svixBody))
	cfg := connection.WebhookInConfig{Auth: connection.AuthSvix}
	if !verifyWebhook(cfg, svixSecret, r, []byte(svixBody)) {
		t.Fatal("a fresh signature should verify")
	}
	// The example's 2021 timestamp is long outside the window today.
	r.Header = svixHeaders(svixID, svixTS, svixSig)
	if verifyWebhook(cfg, svixSecret, r, []byte(svixBody)) {
		t.Fatal("a 2021 signature should be too old")
	}
}
