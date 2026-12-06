package app

import (
	"context"
	"errors"
	"strings"

	"codex_go/appserver"
	"codex_go/appserverdaemon"
)

func interactiveLocalReleaseStartupThreadHandler(backend *interactiveLocalSessionBackend) func(string) error {
	return func(threadID string) error {
		threadID = strings.TrimSpace(threadID)
		if backend == nil || backend.router == nil {
			return errors.New("local app server is unavailable")
		}
		if threadID == "" {
			return errors.New("startup thread id is empty")
		}
		_, err := backend.request(appserver.MethodThreadUnsubscribe, appserver.ThreadUnsubscribeParams{ThreadID: threadID})
		return err
	}
}

func interactiveRemoteReleaseStartupThreadHandler(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint) func(string) error {
	return func(threadID string) error {
		threadID = strings.TrimSpace(threadID)
		if threadID == "" {
			return errors.New("startup thread id is empty")
		}
		client, err := openRemoteSessionClient(ctx, endpoint)
		if err != nil {
			return err
		}
		defer client.close()
		var response appserver.ThreadUnsubscribeResponse
		return remoteSessionRequest(ctx, client, appserver.MethodThreadUnsubscribe, appserver.ThreadUnsubscribeParams{ThreadID: threadID}, &response)
	}
}
