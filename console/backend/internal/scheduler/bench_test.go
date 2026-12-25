package scheduler

import (
	"context"
	"fmt"
	"testing"
)

func benchmarkNodes(count int) []NodeCapacity {
	const totalBytes = int64(32) * 1024 * 1024 * 1024
	nodes := make([]NodeCapacity, count)
	for i := range nodes {
		usedFraction := 0.10 + 0.75*float64(i)/float64(max(count, 1))
		nodes[i] = NodeCapacity{
			Name:          fmt.Sprintf("bench-node-%03d", i),
			Online:        true,
			MaxCPU:        16,
			MemUsedBytes:  int64(float64(totalBytes) * usedFraction),
			MemTotalBytes: totalBytes,
		}
	}
	if count > 0 {
		nodes[count/2].Online = false
		nodes[count/2].NetworkIssue = "network preflight failed"
	}
	return nodes
}

func BenchmarkSelect(b *testing.B) {
	sched := New()
	requirements := Requirements{MemoryMB: 8192, VCPU: 4}
	ctx := context.Background()

	for _, count := range []int{6, 64} {
		nodes := benchmarkNodes(count)
		b.Run(fmt.Sprintf("nodes=%d", count), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := sched.Select(ctx, nodes, requirements); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
