package handler_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
)

func sign(value string) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(value))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
