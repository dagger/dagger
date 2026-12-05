package mac

//go:generate:include mac.proto terminal.proto
//go:generate protoc --gogoslick_out=plugins=grpc,paths=source_relative:. terminal.proto
