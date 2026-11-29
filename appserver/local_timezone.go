package appserver

import (
	"sync"

	"codex_go/envutil"
)

var (
	localTimezoneOnce sync.Once
	localTimezone     string
)

func localTimezoneName() string {
	localTimezoneOnce.Do(func() {
		localTimezone = resolveLocalTimezoneName()
	})
	return localTimezone
}

func resolveLocalTimezoneName() string {
	return envutil.LocalTimezoneName()
}
