package remote

import (
	"testing"
	"time"

	pb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/thought-machine/please/src/core"
)

// posixUsage serialises a POSIXResourceUsage message by hand, to match what a worker sends.
func posixUsage(t *testing.T, user, system time.Duration, memoryBytes int64) *anypb.Any {
	t.Helper()
	var b []byte
	for i, d := range []time.Duration{user, system} {
		v, err := proto.Marshal(durationpb.New(d))
		assert.NoError(t, err)
		b = protowire.AppendTag(b, protowire.Number(i+1), protowire.BytesType)
		b = protowire.AppendBytes(b, v)
	}
	b = protowire.AppendTag(b, 3, protowire.VarintType)
	b = protowire.AppendVarint(b, uint64(memoryBytes))
	// A field we don't read, which must be skipped.
	b = protowire.AppendTag(b, 15, protowire.VarintType)
	b = protowire.AppendVarint(b, 7)
	return &anypb.Any{TypeUrl: "type.googleapis.com/" + posixUsageType, Value: b}
}

func executedMetadata(worker string, aux ...*anypb.Any) *pb.ExecutedActionMetadata {
	return &pb.ExecutedActionMetadata{
		Worker:                      worker,
		ExecutionStartTimestamp:     timestamppb.New(time.Unix(1000, 0)),
		ExecutionCompletedTimestamp: timestamppb.New(time.Unix(1012, 0)),
		AuxiliaryMetadata:           aux,
	}
}

func TestUsageFromMetadata(t *testing.T) {
	u, ok := usageFromMetadata(executedMetadata("worker-1", posixUsage(t, 3*time.Second, 500*time.Millisecond, 8<<30)))
	assert.True(t, ok)
	assert.Equal(t, "worker-1", u.worker)
	assert.Equal(t, int64(8<<30), u.memoryBytes)
	assert.Equal(t, 3500*time.Millisecond, u.cpu)
	assert.Equal(t, 12*time.Second, u.execution)
}

func TestUsageFromMetadataIgnoresOtherMetadata(t *testing.T) {
	other := &anypb.Any{TypeUrl: "type.googleapis.com/buildbarn.resourceusage.MonetaryResourceUsage", Value: []byte{1, 2, 3}}
	_, ok := usageFromMetadata(executedMetadata("worker-1", other))
	assert.False(t, ok)
	_, ok = usageFromMetadata(executedMetadata("worker-1"))
	assert.False(t, ok)
	_, ok = usageFromMetadata(nil)
	assert.False(t, ok)
}

func TestUsageFromMetadataRejectsMalformedUsage(t *testing.T) {
	bad := &anypb.Any{TypeUrl: "type.googleapis.com/" + posixUsageType, Value: []byte{0x0a, 0x7f}}
	_, ok := usageFromMetadata(executedMetadata("worker-1", bad))
	assert.False(t, ok)
}

func TestUsageTrackerKeepsLargest(t *testing.T) {
	var tracker usageTracker
	small, big := core.NewBuildTarget(core.ParseBuildLabel("//pkg:small", "")), core.NewBuildTarget(core.ParseBuildLabel("//pkg:big", ""))
	digest := &pb.Digest{Hash: "abc", SizeBytes: 1}

	tracker.record(small, digest, executedMetadata("worker-1", posixUsage(t, time.Second, 0, 100)))
	tracker.record(big, digest, executedMetadata("worker-2", posixUsage(t, time.Second, 0, 5000)))
	tracker.record(small, digest, executedMetadata("worker-3", posixUsage(t, time.Second, 0, 200)))
	_, ok := tracker.record(small, digest, executedMetadata("worker-4")) // no usage reported
	assert.False(t, ok)

	executed, reported, largest := tracker.summary()
	assert.Equal(t, 4, executed)
	assert.Equal(t, 3, reported)
	assert.Equal(t, big, largest.target)
	assert.Equal(t, "worker-2", largest.worker)
	assert.Equal(t, int64(5000), largest.memoryBytes)
}
