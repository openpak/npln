package lbpb

import "google.golang.org/grpc"

// WireServiceName is the exact gRPC service path dialed by the PlateUp! Switch client.
const WireServiceName = "nn.npln.leaderboard.v1.LeaderboardService"

// RegisterWireService registers srv under the exact wire service name
// "nn.npln.leaderboard.v1.LeaderboardService" while keeping the protobuf
// descriptors in package nn.npln.leaderboard.v1_plateup so they coexist cleanly
// with Splatoon 3's proto/leaderboard/v1 descriptors inside the shared nplnd binary.
func RegisterWireService(s grpc.ServiceRegistrar, srv LeaderboardServiceServer) {
	desc := LeaderboardService_ServiceDesc
	desc.ServiceName = WireServiceName
	s.RegisterService(&desc, srv)
}
