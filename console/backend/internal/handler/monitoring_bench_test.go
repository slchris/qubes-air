package handler

import (
	"context"
	"fmt"
	"testing"

	"github.com/slchris/qubes-air/console/internal/models"
)

func benchmarkMonitoringZones(pages int) []*models.Zone {
	zones := make([]*models.Zone, 0, pages*monitoringPageSize)
	for i := 0; i < pages*monitoringPageSize; i++ {
		zones = append(zones, &models.Zone{
			ID:     fmt.Sprintf("bench-zone-%04d", i),
			Name:   fmt.Sprintf("zone-%04d", i),
			Status: models.ZoneStatusConnected,
		})
	}
	return zones
}

func benchmarkMonitoringQubes(pages int) []*models.Qube {
	qubes := make([]*models.Qube, 0, pages*monitoringPageSize)
	for i := 0; i < pages*monitoringPageSize; i++ {
		qubes = append(qubes, &models.Qube{
			ID:          fmt.Sprintf("bench-qube-%04d", i),
			Name:        fmt.Sprintf("qube-%04d", i),
			Status:      models.QubeStatusRunning,
			AgentHealth: models.AgentHealthHealthy,
		})
	}
	return qubes
}

func BenchmarkListMonitoringZones(b *testing.B) {
	ctx := context.Background()
	for _, pages := range []int{1, 5} {
		lister := monitoringZonesStub{zones: benchmarkMonitoringZones(pages)}
		b.Run(fmt.Sprintf("pages=%d", pages), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				zones, err := listMonitoringZones(ctx, lister)
				if err != nil {
					b.Fatal(err)
				}
				if len(zones) != pages*monitoringPageSize {
					b.Fatalf("want %d zones, got %d", pages*monitoringPageSize, len(zones))
				}
			}
		})
	}
}

func BenchmarkListMonitoringQubes(b *testing.B) {
	ctx := context.Background()
	for _, pages := range []int{1, 5} {
		lister := monitoringQubesStub{qubes: benchmarkMonitoringQubes(pages)}
		b.Run(fmt.Sprintf("pages=%d", pages), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				qubes, err := listMonitoringQubes(ctx, lister)
				if err != nil {
					b.Fatal(err)
				}
				if len(qubes) != pages*monitoringPageSize {
					b.Fatalf("want %d qubes, got %d", pages*monitoringPageSize, len(qubes))
				}
			}
		})
	}
}
