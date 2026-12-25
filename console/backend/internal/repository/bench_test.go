package repository

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/slchris/qubes-air/console/internal/database"
	"github.com/slchris/qubes-air/console/internal/models"
)

func benchmarkRepository(b *testing.B) (QubeRepository, context.Context, string) {
	b.Helper()
	cfg := database.DefaultConfig()
	cfg.DSN = filepath.Join(b.TempDir(), "bench.db")
	db, err := database.New(cfg)
	if err != nil {
		b.Fatalf("open database: %v", err)
	}
	b.Cleanup(func() {
		if err := db.Close(); err != nil {
			b.Errorf("close database: %v", err)
		}
	})

	ctx := context.Background()
	zoneRepo := NewZoneRepository(db)
	if err := zoneRepo.Create(ctx, &models.Zone{
		ID:        "bench-zone",
		Name:      "Benchmark Zone",
		Type:      models.ZoneTypeProxmox,
		Status:    models.ZoneStatusConnected,
		CreatedAt: time.Unix(0, 0).UTC(),
		UpdatedAt: time.Unix(0, 0).UTC(),
	}); err != nil {
		b.Fatalf("seed zone: %v", err)
	}

	repo := NewQubeRepository(db)
	const seededQubes = 500
	for i := 0; i < seededQubes; i++ {
		qube := &models.Qube{
			ID:        fmt.Sprintf("bench-qube-%04d", i),
			Name:      fmt.Sprintf("qube-%04d", i),
			Type:      models.QubeTypeApp,
			ZoneID:    "bench-zone",
			Status:    models.QubeStatusRunning,
			Spec:      models.QubeSpec{VCPU: 2, Memory: 2048},
			CreatedAt: time.Unix(int64(i), 0).UTC(),
			UpdatedAt: time.Unix(int64(i), 0).UTC(),
		}
		if err := repo.Create(ctx, qube); err != nil {
			b.Fatalf("seed qube %d: %v", i, err)
		}
	}
	return repo, ctx, "bench-qube-0250"
}

func BenchmarkQubeRepository(b *testing.B) {
	repo, ctx, existingID := benchmarkRepository(b)

	b.Run("GetByID", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			qube, err := repo.GetByID(ctx, existingID)
			if err != nil {
				b.Fatal(err)
			}
			if qube.ID != existingID {
				b.Fatalf("want %q, got %q", existingID, qube.ID)
			}
		}
	})

	b.Run("ListFirstPage", func(b *testing.B) {
		opts := DefaultQubeListOptions()
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			qubes, err := repo.List(ctx, opts)
			if err != nil {
				b.Fatal(err)
			}
			if len(qubes) != opts.Limit {
				b.Fatalf("want %d qubes, got %d", opts.Limit, len(qubes))
			}
		}
	})

	b.Run("ListFiltered", func(b *testing.B) {
		opts := DefaultQubeListOptions()
		opts.Status = string(models.QubeStatusRunning)
		opts.Limit = 50
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			qubes, err := repo.List(ctx, opts)
			if err != nil {
				b.Fatal(err)
			}
			if len(qubes) != opts.Limit {
				b.Fatalf("want %d qubes, got %d", opts.Limit, len(qubes))
			}
		}
	})

	b.Run("UpdateStatus", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := repo.UpdateStatus(ctx, existingID, models.QubeStatusStopped); err != nil {
				b.Fatal(err)
			}
		}
	})
}
