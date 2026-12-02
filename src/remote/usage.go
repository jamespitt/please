package remote

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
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

// usageFileActions is the number of actions that are listed in the usage file.
const usageFileActions = 20

// A usageTracker keeps track of the resources used by the actions that this client has executed.
type usageTracker struct {
	mutex sync.Mutex
	// The number of executed actions that we have seen.
	executed int
	// The number of those that reported their resource usage.
	reported int
	// The total CPU time that those reported.
	cpu time.Duration
	// The reported actions that used the most memory, largest first.
	largest []actionUsage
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
	t.cpu += u.cpu
	// Insert after any action of the same size, so the first one we saw is listed first.
	i, _ := slices.BinarySearchFunc(t.largest, u, func(a, b actionUsage) int {
		if a.memoryBytes >= b.memoryBytes {
			return -1
		}
		return 1
	})
	if i < usageFileActions {
		t.largest = slices.Insert(t.largest, i, u)
		if len(t.largest) > usageFileActions {
			t.largest = t.largest[:usageFileActions]
		}
	}
	return u, true
}

// A usageSummary is a snapshot of a usageTracker.
type usageSummary struct {
	executed, reported int
	cpu                time.Duration
	largest            []actionUsage
}

// summary returns the totals so far and the actions that used the most memory.
func (t *usageTracker) summary() usageSummary {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	return usageSummary{executed: t.executed, reported: t.reported, cpu: t.cpu, largest: slices.Clone(t.largest)}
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

// ReportUsage logs a summary of the resources used by the actions that this client executed remotely, and writes
// it to the file configured by remote.UsageFile if there is one.
func (c *Client) ReportUsage() {
	s := c.usage.summary()
	if s.reported > 0 {
		largest := s.largest[0]
		log.Info("Largest of %d remotely executed actions (%d reported usage): %s used %s of memory (on %s)%s",
			s.executed, s.reported, largest.target.Label, humanize.IBytes(uint64(max(largest.memoryBytes, 0))), largest.worker,
			c.actionURL(largest.digest, true))
	}
	if file := c.state.Config.Remote.UsageFile; file != "" {
		if err := c.writeUsageFile(file, s); err != nil {
			log.Warning("Failed to write remote usage summary to %s: %s", file, err)
		}
	}
}

// The JSON structures written to the usage file. Memory is in bytes and times in seconds.
type usageFile struct {
	ExecutedActions int `json:"executed_actions"`
	// The number of executed actions whose worker reported resource usage; only these are counted below.
	ReportedActions int     `json:"reported_actions"`
	MaxMemoryBytes  int64   `json:"max_memory_bytes"`
	TotalCPUSeconds float64 `json:"total_cpu_seconds"`
	// The actions that used the most memory, largest first.
	LargestActions []usageFileAction `json:"largest_actions"`
}

type usageFileAction struct {
	Target           string  `json:"target"`
	Action           string  `json:"action"`
	URL              string  `json:"url,omitempty"`
	Worker           string  `json:"worker,omitempty"`
	MemoryBytes      int64   `json:"memory_bytes"`
	CPUSeconds       float64 `json:"cpu_seconds"`
	ExecutionSeconds float64 `json:"execution_seconds"`
}

func (c *Client) writeUsageFile(file string, s usageSummary) error {
	out := usageFile{
		ExecutedActions: s.executed,
		ReportedActions: s.reported,
		TotalCPUSeconds: s.cpu.Seconds(),
		LargestActions:  make([]usageFileAction, 0, len(s.largest)),
	}
	for _, u := range s.largest {
		out.LargestActions = append(out.LargestActions, usageFileAction{
			Target:           u.target.Label.String(),
			Action:           u.digest.Hash,
			URL:              c.actionURL(u.digest, false),
			Worker:           u.worker,
			MemoryBytes:      u.memoryBytes,
			CPUSeconds:       u.cpu.Seconds(),
			ExecutionSeconds: u.execution.Seconds(),
		})
	}
	if len(s.largest) > 0 {
		out.MaxMemoryBytes = s.largest[0].memoryBytes
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), core.DirPermissions); err != nil {
		return err
	}
	return os.WriteFile(file, append(b, '\n'), 0o644)
}
