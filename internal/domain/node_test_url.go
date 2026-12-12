package domain

import (
	"errors"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

const DefaultNodeTestURL = "http://www.gstatic.com/generate_204"

// ValidateNodeTestURL checks the HTTP target used by mihomo's latency probe.
// Errors may reach the terminal, so they never include the URL.
func ValidateNodeTestURL(value string) error {
	target, err := url.ParseRequestURI(value)
	if err != nil || target.Hostname() == "" || (target.Scheme != "http" && target.Scheme != "https") ||
		target.User != nil || strings.Contains(value, "#") || strings.IndexFunc(value, unicode.IsSpace) >= 0 {
		return errors.New("延迟测试地址须为有效的 HTTP(S) URL，不能包含登录凭据、空白或片段")
	}
	if strings.HasSuffix(target.Host, ":") {
		return errors.New("延迟测试地址端口无效")
	}
	if port := target.Port(); port != "" {
		number, err := strconv.ParseUint(port, 10, 16)
		if err != nil || number == 0 {
			return errors.New("延迟测试地址端口须为 1–65535")
		}
	}
	return nil
}
