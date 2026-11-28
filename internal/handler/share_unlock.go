package handler

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
)

const shareUnlockTTL = 15 * time.Minute

type ShareUnlock struct {
	Key    string
	Secure bool
}

func (u ShareUnlock) signature(share *model.ShareLink, expiry string) string {
	mac := hmac.New(sha256.New, []byte(u.Key))
	mac.Write([]byte("filemonk-share-unlock\x00" + share.Token + "\x00" + *share.PasswordHash + "\x00" + expiry))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (u ShareUnlock) setCookie(w http.ResponseWriter, share *model.ShareLink) {
	expires := time.Now().Add(shareUnlockTTL)
	expiry := strconv.FormatInt(expires.Unix(), 10)
	http.SetCookie(w, &http.Cookie{
		Name: middleware.ShareUnlockCookie, Value: expiry + "." + u.signature(share, expiry),
		Path: "/api/v1/s/" + share.Token, Expires: expires, MaxAge: int(shareUnlockTTL.Seconds()),
		HttpOnly: true, Secure: u.Secure, SameSite: http.SameSiteLaxMode,
	})
}

func (u ShareUnlock) validCookie(r *http.Request, share *model.ShareLink) bool {
	cookie, err := r.Cookie(middleware.ShareUnlockCookie)
	if err != nil || share.PasswordHash == nil {
		return false
	}
	expiry, signature, ok := strings.Cut(cookie.Value, ".")
	if !ok {
		return false
	}
	unix, err := strconv.ParseInt(expiry, 10, 64)
	return err == nil && time.Now().Unix() < unix && hmac.Equal([]byte(signature), []byte(u.signature(share, expiry)))
}
