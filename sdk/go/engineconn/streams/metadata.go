package streams

const (
	// ServerPath upgrades a local session request to a reverse gRPC connection.
	ServerPath      = "/socketServer"
	ServerProtocol  = "dagger-socket-v1"
	ServerIDMetaKey = "dagger-socket-server"
	// SocketIDMetaKey is the request header that names the Socket to connect
	// to. The engine and SDK both use the GraphQL socket ID.
	SocketIDMetaKey = "dagger-socket-id"
	// SocketConnectedMetaKey is the response header that says that the
	// connection is open. Without it, the call failed: its status says why.
	SocketConnectedMetaKey = "dagger-socket-connected"
)
