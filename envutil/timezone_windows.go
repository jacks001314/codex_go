//go:build windows

package envutil

import (
	"strings"

	"golang.org/x/sys/windows/registry"
)

func windowsRegionCode() string {
	key, err := registry.OpenKey(registry.CURRENT_USER, `Control Panel\International\Geo`, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer key.Close()
	region, _, err := key.GetStringValue("Name")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(region)
}
