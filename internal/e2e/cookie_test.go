//go:build linux

package e2e

import "net/http"

// http_CookieHeader carries operator auth onto the websocket upgrade.
func http_CookieHeader(cookie string) http.Header {
	h := http.Header{}
	h.Set("Cookie", cookie)
	return h
}
