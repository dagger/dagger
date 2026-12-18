package streams

//go:generate:include *.proto
//go:generate protoc --go_out=paths=source_relative:. --go-grpc_out=paths=source_relative:. stream.proto git_auth.proto registry_auth.proto secret.proto
