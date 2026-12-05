package appserver

type connectionServerRequestSink struct {
	connectionID string
	router       *RuntimeRouter
	send         func(*ServerRequest)
}

func (s connectionServerRequestSink) SendServerRequest(request *ServerRequest) {
	if s.send != nil {
		enabled := false
		if s.router != nil {
			value := s.router.connectionExperimentalAPI(s.connectionID)
			enabled = value != nil && *value
		}
		s.send(serverRequestForExperimentalAPI(request, enabled))
	}
}

func (s connectionServerRequestSink) SendServerRequestToConnection(connectionID string, request *ServerRequest) {
	if normalizeConnectionID(connectionID) != normalizeConnectionID(s.connectionID) {
		return
	}
	s.SendServerRequest(request)
}
