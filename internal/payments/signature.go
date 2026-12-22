package payments

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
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

// verify checks a header of the form "t=<unix seconds>,v1=<hex>".
func verify(secret, header string, body []byte) error {
	bad := web.Fail(http.StatusUnauthorized, "bad_signature", "The X-Signature header is missing or wrong.")
	first, second, _ := strings.Cut(header, ",")
	t, hasTime := strings.CutPrefix(first, "t=")
	v1, hasMAC := strings.CutPrefix(strings.TrimSpace(second), "v1=")
	seconds, timeErr := strconv.ParseInt(t, 10, 64)
	got, hexErr := hex.DecodeString(v1)
	if !hasTime || !hasMAC || timeErr != nil || hexErr != nil {
		return bad
	}
	// hmac.Equal always takes the same time. An ordinary comparison stops at the
	// first wrong byte, which lets an attacker guess the signature bit by bit.
	if !hmac.Equal(got, mac(secret, t, body)) {
		return bad
	}
	if age := time.Since(time.Unix(seconds, 0)); age > maxAge || age < -maxAge {
		return web.Fail(http.StatusUnauthorized, "stale_signature", "This was signed more than 5 minutes from now. Sign it again.")
	}
	return nil
}
