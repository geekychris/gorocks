package proto

import (
	"reflect"
	"testing"

	"google.golang.org/protobuf/proto"
)

func TestServiceDescriptorListsMembershipRPCs(t *testing.T) {
	methods := File_api_proto_rocksdb_proto.Services().Get(0).Methods()
	var got []string
	for i := 0; i < methods.Len(); i++ {
		got = append(got, string(methods.Get(i).Name()))
	}
	want := []string{"Put", "Get", "Delete", "StreamGet", "ClusterStatus", "AddClusterMember", "RemoveClusterMember"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("methods = %v, want %v", got, want)
	}
}

func TestMembershipMessagesRoundTrip(t *testing.T) {
	for _, m := range []proto.Message{
		&AddClusterMemberRequest{NodeId: "n", RaftAddress: "h:1"},
		&AddClusterMemberResponse{Success: true, Error: "e", LeaderHint: "h", LeaderGrpcAddress: "g", Peers: []string{"a=1", "b=2"}},
		&RemoveClusterMemberRequest{NodeId: "n"},
		&RemoveClusterMemberResponse{Success: true, Error: "e", LeaderHint: "h", LeaderGrpcAddress: "g", Peers: []string{"a=1"}},
	} {
		b, err := proto.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		out := m.ProtoReflect().New().Interface()
		if err := proto.Unmarshal(b, out); err != nil {
			t.Fatal(err)
		}
		if !proto.Equal(m, out) {
			t.Fatalf("round trip mismatch: %v vs %v", m, out)
		}
	}
}
