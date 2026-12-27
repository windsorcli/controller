package stub

import (
	"context"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/windsorcli/controller/tests/e2e/internal/contract"
)

// memoryLimitFile has the memory limit of the container.
var memoryLimitFile = "/sys/fs/cgroup/memory.max"

// useMemory takes memory until the kernel stops the process. It refuses to
// start in a container that has no limit, because it would take the memory of
// the host.
func useMemory(ctx context.Context) error {
	data, err := os.ReadFile(memoryLimitFile)
	if err != nil {
		return fail(contract.Internal, "stub script: useMemory needs a container with a memory limit")
	}
	limit, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return fail(contract.Internal, "stub script: useMemory needs a memory limit, and this container has none")
	}

	const chunk = 1 << 20
	var held [][]byte
	for size := int64(0); size < 2*limit; size += chunk {
		if err := ctx.Err(); err != nil {
			return err
		}
		block := make([]byte, chunk)
		for i := 0; i < chunk; i += os.Getpagesize() {
			block[i] = 1
		}
		held = append(held, block)
		time.Sleep(time.Millisecond)
	}
	return fail(contract.Internal, "stub script: the process has %d MiB, which is two times its limit, and still runs", len(held))
}
