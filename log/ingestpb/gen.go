// Package ingestpb is the push contract between the log-store sink
// (hook.LogStoreCore) and a log store that implements SystemLogIngestServer.
package ingestpb

//go:generate protoc -I . --go_out=. --go_opt=paths=source_relative --go-grpc_out=. --go-grpc_opt=paths=source_relative system_log_ingest.proto

// MaxRequestBytes is the largest serialized AppendRequest a server must accept.
// The producer never builds a larger batch (LogStoreConfig.BatchBytes is capped
// below it) and drops single records that would not fit; a server answers
// INVALID_ARGUMENT above it. Servers should raise their gRPC receive limit above
// this value so an oversized request reaches the handler instead of being
// rejected by the transport with RESOURCE_EXHAUSTED, which the producer would
// retry.
const MaxRequestBytes = 4 << 20
