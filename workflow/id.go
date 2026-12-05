package workflow

import (
	"crypto/rand"
	"encoding/hex"
	"strconv"
	"sync/atomic"
)

var (
	idProcessPrefix string
	idCounter       atomic.Uint64
)

func init() {
	var b [4]byte
	if _, err := rand.Read(b[:]); err == nil {
		idProcessPrefix = hex.EncodeToString(b[:])
	} else {
		idProcessPrefix = "00000000"
	}
}

// NewID 生成带前缀的本地唯一 ID，使用启动随机前缀 + 原子递增计数器避免每次调用系统级 CSPRNG。
func NewID(prefix string) string {
	seq := idCounter.Add(1)
	var buf [48]byte
	n := copy(buf[:], prefix)
	buf[n] = '-'
	n++
	n += copy(buf[n:], idProcessPrefix)
	buf[n] = '-'
	n++
	res := strconv.AppendUint(buf[:n], seq, 36)
	return string(res)
}

func history(input HistoryInput) ExecutionHistory {
	return ExecutionHistory{
		ID: NewID("hist"), InstanceID: input.InstanceID, Type: input.Type, Message: input.Message,
		State: input.State, TaskID: input.TaskID, Task: input.Task, Event: input.Event,
		Payload: cloneMap(input.Payload), CreatedAt: input.CreatedAt,
	}
}

func cloneMap(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
