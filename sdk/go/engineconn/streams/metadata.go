package streams

const (
	// SocketIDMetaKey is the request header that names the Socket to connect
	// to, as an encoded ID.
	SocketIDMetaKey = "dagger-socket-id"
	// SocketConnectedMetaKey is the response header that says that the
	// connection is open. Without it, the call failed: its status says why.
	SocketConnectedMetaKey = "dagger-socket-connected"
)
