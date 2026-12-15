package streams

const (
	// ObjectIDMetaKey identifies the receiver of an RPC. Socket.Connect
	// uses the ID of the Socket to connect to.
	ObjectIDMetaKey = "dagger-object-id"
	// SocketConnectedMetaKey is the response header that says that the
	// connection is open. Without it, the call failed: its status says why.
	SocketConnectedMetaKey = "dagger-socket-connected"
)
