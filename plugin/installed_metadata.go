package plugin

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
)

const (
	// MaxRemoteInstallMetadataBytes bounds a remote plugin install receipt.
	MaxRemoteInstallMetadataBytes int64 = 16 * 1024
	// MaxRemotePluginIDBytes bounds a remote plugin identifier.
	MaxRemotePluginIDBytes = 1024
)

// RemotePluginMetadataInvalidError reports a receipt that exists but cannot be
// trusted. A missing receipt is reported separately with found=false.
type RemotePluginMetadataInvalidError struct{ Message string }

func (e *RemotePluginMetadataInvalidError) Error() string { return e.Message }

// ReadRemotePluginIDFile reads one remote plugin install receipt with the
// limits Rust applies (Rust #68024): the final path component must be a
// regular file that is not a symlink, the receipt is capped at
// MaxRemoteInstallMetadataBytes, and the persisted id at MaxRemotePluginIDBytes.
func ReadRemotePluginIDFile(path string) (string, bool, error) {
	file, err := openRegularFileRead(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	defer file.Close()
	contents, err := io.ReadAll(io.LimitReader(file, MaxRemoteInstallMetadataBytes+1))
	if err != nil {
		return "", false, err
	}
	if int64(len(contents)) > MaxRemoteInstallMetadataBytes {
		return "", false, &RemotePluginMetadataInvalidError{Message: "remote installation metadata exceeds its byte limit"}
	}
	var metadata remotePluginInstallMetadata
	if err := json.Unmarshal(contents, &metadata); err != nil {
		return "", false, &RemotePluginMetadataInvalidError{Message: fmt.Sprintf("failed to parse remote plugin install metadata: %v", err)}
	}
	if metadata.SchemaVersion != RemotePluginInstallMetadataSchemaVersion {
		return "", false, &RemotePluginMetadataInvalidError{Message: fmt.Sprintf("unsupported remote plugin install metadata schema version: %d", metadata.SchemaVersion)}
	}
	remotePluginID := strings.TrimSpace(metadata.RemotePluginID)
	if remotePluginID == "" {
		return "", false, &RemotePluginMetadataInvalidError{Message: "invalid remote plugin install metadata: remote plugin id must not be blank"}
	}
	if len(remotePluginID) > MaxRemotePluginIDBytes {
		return "", false, &RemotePluginMetadataInvalidError{Message: "remote plugin ID exceeds its byte limit"}
	}
	return remotePluginID, true, nil
}
