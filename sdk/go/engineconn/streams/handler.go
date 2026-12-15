package streams

// ListenerHandler is one of the services an SDK can register for a listener.
// The generated server implementations embed the corresponding base type.
type ListenerHandler interface {
	listenerHandler()
}

func (UnimplementedSocketServer) listenerHandler()                {}
func (UnimplementedGitHTTPAuthServer) listenerHandler()           {}
func (UnimplementedContainerRegistryAuthServer) listenerHandler() {}
