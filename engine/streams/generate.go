package streams

//go:generate:include *.proto
//go:generate protoc --go_out=. --go_opt=paths=source_relative stream.proto
