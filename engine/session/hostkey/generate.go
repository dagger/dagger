package hostkey

//go:generate:include *.proto
//go:generate protoc --gogoslick_out=plugins=grpc:. hostkey.proto
