package remote

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	pb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	tracker.record(small, digest, executedMetadata("worker-3", posixUsage(t, 2*time.Second, 0, 200)))
	_, ok := tracker.record(small, digest, executedMetadata("worker-4")) // no usage reported
	assert.False(t, ok)

	s := tracker.summary()
	assert.Equal(t, 4, s.executed)
	assert.Equal(t, 3, s.reported)
	assert.Equal(t, 4*time.Second, s.cpu)
	if assert.Len(t, s.largest, 3) {
		assert.Equal(t, big, s.largest[0].target)
		assert.Equal(t, "worker-2", s.largest[0].worker)
		assert.Equal(t, []int64{5000, 200, 100}, []int64{s.largest[0].memoryBytes, s.largest[1].memoryBytes, s.largest[2].memoryBytes})
	}
}

func TestUsageTrackerIsBounded(t *testing.T) {
	var tracker usageTracker
	target := core.NewBuildTarget(core.ParseBuildLabel("//pkg:target", ""))
	digest := &pb.Digest{Hash: "abc", SizeBytes: 1}
	for i := 0; i < 3*usageFileActions; i++ {
		// Not in order, to exercise inserting at every position.
		tracker.record(target, digest, executedMetadata("worker", posixUsage(t, 0, 0, int64((i*7)%(3*usageFileActions)))))
	}
	s := tracker.summary()
	assert.Equal(t, 3*usageFileActions, s.reported)
	assert.Len(t, s.largest, usageFileActions)
	for i := 1; i < len(s.largest); i++ {
		assert.GreaterOrEqual(t, s.largest[i-1].memoryBytes, s.largest[i].memoryBytes)
	}
	assert.Equal(t, int64(3*usageFileActions-1), s.largest[0].memoryBytes)
	assert.Equal(t, int64(2*usageFileActions), s.largest[usageFileActions-1].memoryBytes)
}

func TestWriteUsageFile(t *testing.T) {
	state := core.NewDefaultBuildState()
	state.Config.Remote.DisplayURL = "https://browser.example.com"
	state.Config.Remote.Instance = "mettle"
	state.Config.Remote.UsageFile = filepath.Join(t.TempDir(), "log", "usage.json")
	c := &Client{state: state}
	target := core.NewBuildTarget(core.ParseBuildLabel("//pkg:big", ""))
	digest := &pb.Digest{Hash: "abc", SizeBytes: 12}
	c.usage.record(target, digest, executedMetadata("worker-2", posixUsage(t, 3*time.Second, 0, 5000)))
	c.usage.record(target, digest, executedMetadata("worker-3")) // no usage reported

	c.ReportUsage()

	b, err := os.ReadFile(state.Config.Remote.UsageFile)
	require.NoError(t, err)
	var got usageFile
	require.NoError(t, json.Unmarshal(b, &got))
	assert.Equal(t, usageFile{
		ExecutedActions: 2,
		ReportedActions: 1,
		MaxMemoryBytes:  5000,
		TotalCPUSeconds: 3,
		LargestActions: []usageFileAction{{
			Target:           "//pkg:big",
			Action:           "abc",
			URL:              "https://browser.example.com/action/mettle/abc/12/",
			Worker:           "worker-2",
			MemoryBytes:      5000,
			CPUSeconds:       3,
			ExecutionSeconds: 12,
		}},
	}, got)
}

func TestWriteUsageFileWithoutActions(t *testing.T) {
	state := core.NewDefaultBuildState()
	state.Config.Remote.UsageFile = filepath.Join(t.TempDir(), "usage.json")
	(&Client{state: state}).ReportUsage()

	b, err := os.ReadFile(state.Config.Remote.UsageFile)
	require.NoError(t, err)
	assert.Contains(t, string(b), `"largest_actions": []`)
	assert.Contains(t, string(b), `"max_memory_bytes": 0`)
}
