package hostshare

//go:generate:include *.proto
//go:generate protoc --gogoslick_out=plugins=grpc:. hostshare.proto
