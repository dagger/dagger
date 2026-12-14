package streams

const (
	// ServerPath upgrades a local session request to a reverse gRPC connection.
	ServerPath      = "/socketServer"
	ServerProtocol  = "dagger-socket-v1"
	ServerIDMetaKey = "dagger-socket-server"
	// SocketIDMetaKey is the request header that names the Socket to connect
	// to on an SDK-to-engine call.
	SocketIDMetaKey = "dagger-socket-id"
	// ListenerIDMetaKey routes a reverse call to the registered listener.
	ListenerIDMetaKey = "dagger-socket-listener-id"
	// SocketConnectedMetaKey is the response header that says that the
	// connection is open. Without it, the call failed: its status says why.
	SocketConnectedMetaKey = "dagger-socket-connected"
)
