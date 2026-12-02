package remote

import (
	"strings"
	"sync"
	"time"

	pb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/dustin/go-humanize"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/thought-machine/please/src/core"
)

// posixUsageType is the type of the auxiliary metadata that workers attach to an action result to
// report the resources it used. It is defined by buildbarn's resourceusage.proto.
const posixUsageType = "buildbarn.resourceusage.POSIXResourceUsage"

// Field numbers of POSIXResourceUsage that we read.
const (
	userTimeField   = 1
	systemTimeField = 2
	maxMemoryField  = 3
)

// actionUsage is the resources that a worker reported for one executed action.
type actionUsage struct {
	target *core.BuildTarget
	digest *pb.Digest
	worker string
	// The peak memory the worker attributed to the action, in bytes.
	memoryBytes int64
	cpu         time.Duration
	execution   time.Duration
}

// usageFromMetadata extracts the resource usage a worker reported in the metadata of an action result.
// It returns false if the worker did not report any.
func usageFromMetadata(md *pb.ExecutedActionMetadata) (actionUsage, bool) {
	if md == nil {
		return actionUsage{}, false
	}
	for _, a := range md.AuxiliaryMetadata {
		if !strings.HasSuffix(a.GetTypeUrl(), "/"+posixUsageType) {
			continue
		}
		u := actionUsage{worker: md.Worker}
		if md.ExecutionStartTimestamp != nil && md.ExecutionCompletedTimestamp != nil {
			u.execution = md.ExecutionCompletedTimestamp.AsTime().Sub(md.ExecutionStartTimestamp.AsTime())
		}
		if !u.readPOSIXUsage(a.Value) {
			return actionUsage{}, false
		}
		return u, true
	}
	return actionUsage{}, false
}

// readPOSIXUsage reads the fields we care about from a serialised POSIXResourceUsage message.
// We decode it by hand rather than depending on the generated code for a proto that only we care
// about three fields of.
func (u *actionUsage) readPOSIXUsage(b []byte) bool {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return false
		}
		b = b[n:]
		switch {
		case (num == userTimeField || num == systemTimeField) && typ == protowire.BytesType:
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return false
			}
			// The Duration in resourceusage.proto has the same layout as google.protobuf.Duration.
			d := &durationpb.Duration{}
			if err := proto.Unmarshal(v, d); err != nil {
				return false
			}
			u.cpu += d.AsDuration()
			b = b[n:]
		case num == maxMemoryField && typ == protowire.VarintType:
			v, n := protowire.ConsumeVarint(b)
			if n < 0 {
				return false
			}
			u.memoryBytes = int64(v)
			b = b[n:]
		default:
			n := protowire.ConsumeFieldValue(num, typ, b)
			if n < 0 {
				return false
			}
			b = b[n:]
		}
	}
	return true
}

// A usageTracker keeps track of the resources used by the actions that this client has executed.
type usageTracker struct {
	mutex sync.Mutex
	// The number of executed actions that we have seen.
	executed int
	// The number of those that reported their resource usage.
	reported int
	// The reported action that used the most memory.
	largest actionUsage
}

// record notes the usage of an executed action.
func (t *usageTracker) record(target *core.BuildTarget, digest *pb.Digest, md *pb.ExecutedActionMetadata) (actionUsage, bool) {
	u, ok := usageFromMetadata(md)
	t.mutex.Lock()
	defer t.mutex.Unlock()
	t.executed++
	if !ok {
		return u, false
	}
	u.target, u.digest = target, digest
	t.reported++
	if t.largest.target == nil || u.memoryBytes > t.largest.memoryBytes {
		t.largest = u
	}
	return u, true
}

// summary returns the number of executed actions, the number that reported usage, and the largest of them.
func (t *usageTracker) summary() (executed, reported int, largest actionUsage) {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	return t.executed, t.reported, t.largest
}

// recordUsage records the resource usage of an action that was executed (not retrieved from a cache) and logs it.
func (c *Client) recordUsage(target *core.BuildTarget, digest *pb.Digest, ar *pb.ActionResult) {
	if ar == nil {
		return
	}
	if u, ok := c.usage.record(target, digest, ar.ExecutionMetadata); ok {
		log.Debug("Remote resource usage for %s (on %s): memory %s, cpu %s, execution %s%s", target.Label, u.worker,
			humanize.IBytes(uint64(max(u.memoryBytes, 0))), u.cpu.Round(time.Millisecond), u.execution.Round(time.Millisecond),
			c.actionURL(digest, true))
	}
}

// ReportUsage logs a summary of the resources used by the actions that this client executed remotely.
func (c *Client) ReportUsage() {
	executed, reported, largest := c.usage.summary()
	if reported == 0 {
		return
	}
	log.Info("Largest of %d remotely executed actions (%d reported usage): %s used %s of memory (on %s)%s",
		executed, reported, largest.target.Label, humanize.IBytes(uint64(max(largest.memoryBytes, 0))), largest.worker,
		c.actionURL(largest.digest, true))
}
