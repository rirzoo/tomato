package payments

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rirzoo/tomato/internal/web"
)

// maxAge limits how long a stolen webhook could be sent again. It also allows
// for the provider's clock running ahead of ours.
const maxAge = 5 * time.Minute

// Sign builds the X-Signature header for a body, as the provider does.
func Sign(secret string, at time.Time, body []byte) string {
	t := strconv.FormatInt(at.Unix(), 10)
	return "t=" + t + ",v1=" + hex.EncodeToString(mac(secret, t, body))
}

// mac is an HMAC: a fingerprint of the time and body that only someone who
// knows the secret can make. Changing one byte of either changes it.
func mac(secret, t string, body []byte) []byte {
	h := hmac.New(sha256.New, []byte(secret))
	h.Write([]byte(t + "."))
	h.Write(body)
	return h.Sum(nil)
}

// verify checks a header of the form "t=<unix seconds>,v1=<hex>". There may be
// several v1 parts, and one good one is enough: a provider that is changing its
// secret signs with both the old and the new. Other parts are ignored.
func verify(secret, header string, body []byte) error {
	bad := web.Fail(http.StatusUnauthorized, "bad_signature", "The X-Signature header is missing or wrong.")
	var t string
	var signatures []string
	for part := range strings.SplitSeq(header, ",") {
		switch name, value, _ := strings.Cut(strings.TrimSpace(part), "="); name {
		case "t":
			t = value
		case "v1":
			signatures = append(signatures, value)
		}
	}
	seconds, err := strconv.ParseInt(t, 10, 64)
	if err != nil {
		return bad
	}
	want := mac(secret, t, body)
	if !slices.ContainsFunc(signatures, func(v1 string) bool {
		got, err := hex.DecodeString(v1)
		// hmac.Equal always takes the same time. An ordinary comparison stops at the
		// first wrong byte, which lets an attacker guess the signature bit by bit.
		return err == nil && hmac.Equal(got, want)
	}) {
		return bad
	}
	if age := time.Since(time.Unix(seconds, 0)); age > maxAge || age < -maxAge {
		return web.Fail(http.StatusUnauthorized, "stale_signature", "This was signed more than 5 minutes from now. Sign it again.")
	}
	return nil
}
