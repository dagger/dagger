package streams

const (
	// ServerPath upgrades a local session request to a reverse gRPC connection.
	ServerPath      = "/socketServer"
	ServerProtocol  = "dagger-socket-v1"
	ServerIDMetaKey = "dagger-socket-server"
	// ObjectIDMetaKey identifies the receiver of an RPC. Socket.Connect
	// uses a Socket ID toward the engine and a SocketListener ID toward an SDK.
	ObjectIDMetaKey = "dagger-object-id"
	// SocketConnectedMetaKey is the response header that says that the
	// connection is open. Without it, the call failed: its status says why.
	SocketConnectedMetaKey = "dagger-socket-connected"
)
