package envutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// LocalTimezoneName returns the host's stable IANA timezone name when it can
// be resolved. Go reports time.Local as merely "Local" on Windows, while Rust
// resolves the Windows timezone identifier before rendering environment
// context.
func LocalTimezoneName() string {
	if value := strings.TrimSpace(os.Getenv("TZ")); value != "" && !strings.HasPrefix(value, ":") {
		return value
	}
	if runtime.GOOS == "windows" {
		cmd := exec.Command("tzutil", "/g")
		SuppressConsoleWindow(cmd)
		if output, err := cmd.Output(); err == nil {
			windowsID := strings.TrimSpace(string(output))
			if iana := windowsTimezoneIANAForRegion(windowsID, windowsRegionCode()); iana != "" {
				return iana
			}
			if windowsID != "" {
				return windowsID
			}
		}
	} else {
		if value, err := os.ReadFile("/etc/timezone"); err == nil {
			if name := strings.TrimSpace(string(value)); name != "" {
				return name
			}
		}
		if target, err := filepath.EvalSymlinks("/etc/localtime"); err == nil {
			if marker := strings.Index(filepath.ToSlash(target), "/zoneinfo/"); marker >= 0 {
				return filepath.ToSlash(target)[marker+len("/zoneinfo/"):]
			}
		}
	}
	if name := strings.TrimSpace(time.Local.String()); name != "" && name != "Local" {
		return name
	}
	return "Etc/UTC"
}

func windowsTimezoneIANAForRegion(windowsID string, region string) string {
	// The Windows "China Standard Time" zone covers several IANA regions.
	// iana-time-zone, used by Rust Codex, disambiguates it with the user's home
	// region; mirror that result for Hong Kong and Macao instead of always
	// returning the CLDR 001 default (Asia/Shanghai).
	if windowsID == "China Standard Time" {
		switch strings.ToUpper(strings.TrimSpace(region)) {
		case "HK":
			return "Asia/Hong_Kong"
		case "MO":
			return "Asia/Macau"
		}
	}
	return windowsTimezoneIANA[windowsID]
}

var windowsTimezoneIANA = map[string]string{
	"UTC":                            "Etc/UTC",
	"GMT Standard Time":              "Europe/London",
	"Greenwich Standard Time":        "Atlantic/Reykjavik",
	"W. Europe Standard Time":        "Europe/Berlin",
	"Central Europe Standard Time":   "Europe/Budapest",
	"Romance Standard Time":          "Europe/Paris",
	"Central European Standard Time": "Europe/Warsaw",
	"FLE Standard Time":              "Europe/Kyiv",
	"GTB Standard Time":              "Europe/Bucharest",
	"Russian Standard Time":          "Europe/Moscow",
	"Turkey Standard Time":           "Europe/Istanbul",
	"Israel Standard Time":           "Asia/Jerusalem",
	"Arab Standard Time":             "Asia/Riyadh",
	"Arabian Standard Time":          "Asia/Dubai",
	"India Standard Time":            "Asia/Kolkata",
	"China Standard Time":            "Asia/Shanghai",
	"Singapore Standard Time":        "Asia/Singapore",
	"Tokyo Standard Time":            "Asia/Tokyo",
	"Korea Standard Time":            "Asia/Seoul",
	"AUS Eastern Standard Time":      "Australia/Sydney",
	"E. Australia Standard Time":     "Australia/Brisbane",
	"Tasmania Standard Time":         "Australia/Hobart",
	"New Zealand Standard Time":      "Pacific/Auckland",
	"Hawaiian Standard Time":         "Pacific/Honolulu",
	"Alaskan Standard Time":          "America/Anchorage",
	"Pacific Standard Time":          "America/Los_Angeles",
	"Mountain Standard Time":         "America/Denver",
	"US Mountain Standard Time":      "America/Phoenix",
	"Central Standard Time":          "America/Chicago",
	"Eastern Standard Time":          "America/New_York",
	"US Eastern Standard Time":       "America/Indianapolis",
	"Atlantic Standard Time":         "America/Halifax",
	"Newfoundland Standard Time":     "America/St_Johns",
	"E. South America Standard Time": "America/Sao_Paulo",
	"Argentina Standard Time":        "America/Argentina/Buenos_Aires",
	"SA Pacific Standard Time":       "America/Bogota",
	"Pacific SA Standard Time":       "America/Santiago",
	"South Africa Standard Time":     "Africa/Johannesburg",
	"Egypt Standard Time":            "Africa/Cairo",
	"Morocco Standard Time":          "Africa/Casablanca",
}
