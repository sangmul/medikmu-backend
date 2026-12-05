package service

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/auth/domain"
)

const unknownDevice = "Perangkat tidak dikenal"

// describeClient returns the device name and platform for a new session. A name the client sent (X-Device-Name) wins;
// otherwise both come from the User-Agent.
func describeClient(c domain.ClientInfo) (name, platform string) {
	name, platform = cleanDeviceName(c.DeviceName), uaPlatform(c.UserAgent)
	switch c.Platform {
	case "web", "android", "ios":
		platform = c.Platform
	}
	if name == "" {
		name = deviceNameFromUA(c.UserAgent)
	}
	return name, platform
}

func cleanDeviceName(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > 100 {
		s = string([]rune(s)[:100])
	}
	return s
}

func uaPlatform(ua string) string {
	l := strings.ToLower(ua)
	switch {
	case l == "":
		return "unknown"
	case strings.Contains(l, "iphone"), strings.Contains(l, "ipad"), strings.Contains(l, "cfnetwork"):
		return "ios"
	case strings.Contains(l, "android"), strings.Contains(l, "okhttp"):
		return "android"
	case strings.Contains(l, "mozilla"), strings.Contains(l, "opera"):
		return "web"
	}
	return "unknown"
}

// deviceNameFromUA turns a User-Agent into "OS · Browser". It is a display hint, not an identification.
func deviceNameFromUA(ua string) string {
	l := strings.ToLower(ua)
	if l == "" {
		return unknownDevice
	}
	os := ""
	switch {
	case strings.Contains(l, "iphone"):
		os = "iPhone"
	case strings.Contains(l, "ipad"):
		os = "iPad"
	case strings.Contains(l, "android"):
		os = "Android"
	case strings.Contains(l, "windows"):
		os = "Windows"
	case strings.Contains(l, "mac os x"), strings.Contains(l, "macintosh"):
		os = "Mac"
	case strings.Contains(l, "cros"):
		os = "ChromeOS"
	case strings.Contains(l, "linux"):
		os = "Linux"
	}
	browser := ""
	switch {
	case strings.Contains(l, "edg/"), strings.Contains(l, "edge/"):
		browser = "Edge"
	case strings.Contains(l, "opr/"), strings.Contains(l, "opera"):
		browser = "Opera"
	case strings.Contains(l, "firefox/"), strings.Contains(l, "fxios/"):
		browser = "Firefox"
	case strings.Contains(l, "chrome/"), strings.Contains(l, "crios/"):
		browser = "Chrome"
	case strings.Contains(l, "safari/"):
		browser = "Safari"
	case strings.Contains(l, "dart/"), strings.Contains(l, "okhttp"), strings.Contains(l, "cfnetwork"):
		browser = "Aplikasi Medikmu"
	}
	switch {
	case os != "" && browser != "":
		return os + " · " + browser
	case os != "":
		return os
	case browser != "":
		return browser
	}
	return unknownDevice
}
