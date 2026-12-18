package mac

//go:generate:include *.proto
//go:generate protoc --gogoslick_out=plugins=grpc,paths=source_relative:. mac.proto
//go:generate protoc --gogoslick_out=plugins=grpc,paths=source_relative:. management.proto
