package windowsvm

//go:generate:include windows.proto
//go:generate protoc --go_out=paths=source_relative:. --go-grpc_out=paths=source_relative:. windows.proto
