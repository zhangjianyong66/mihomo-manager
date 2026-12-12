package domain

import (
	"strings"
	"testing"
)

func TestNodeTestURL(t *testing.T) {
	for _, value := range []string{DefaultNodeTestURL, "https://example.org/a?q=1&b=2", "http://[::1]:8080/"} {
		if err := ValidateNodeTestURL(value); err != nil {
			t.Errorf("valid URL rejected: %v", err)
		}
	}
	for _, value := range []string{"", "example.org", "file:///tmp/site", "https://", "https://:444/", "https://host:65536", "https://host:/", "https://user:private@host/", "https://host/path#private", "https://host/ bad"} {
		err := ValidateNodeTestURL(value)
		if err == nil || strings.Contains(err.Error(), "private") {
			t.Errorf("invalid URL was accepted or leaked in the error: %v", err)
		}
	}
}
