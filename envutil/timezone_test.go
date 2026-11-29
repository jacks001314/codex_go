package envutil

import "testing"

func TestWindowsTimezoneIANAUsesHomeRegionLikeRust(t *testing.T) {
	tests := []struct {
		name     string
		region   string
		expected string
	}{
		{name: "Hong Kong", region: "HK", expected: "Asia/Hong_Kong"},
		{name: "Macao", region: "MO", expected: "Asia/Macau"},
		{name: "mainland default", region: "CN", expected: "Asia/Shanghai"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := windowsTimezoneIANAForRegion("China Standard Time", test.region); got != test.expected {
				t.Fatalf("windowsTimezoneIANAForRegion() = %q, want %q", got, test.expected)
			}
		})
	}
}

func TestLocalTimezoneNameIsResolved(t *testing.T) {
	if got := LocalTimezoneName(); got == "" || got == "Local" {
		t.Fatalf("LocalTimezoneName() = %q", got)
	}
}
