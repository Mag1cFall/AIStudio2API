package config

import "testing"

func TestWarmWorkerLimitAllowsZero(t *testing.T) {
	cfg, err := Load(writeTestEnv(t, "WARM_WORKER_LIMIT=0\nMAX_ACTIVE_WORKERS=4\n"))
	if err != nil {
		t.Fatalf("Load(WARM_WORKER_LIMIT=0) failed: %v", err)
	}
	if cfg.WarmWorkerLimit != 0 || cfg.MaxActiveWorkers != 4 || len(cfg.Invalid) != 0 {
		t.Fatalf("got warm=%d max=%d invalid=%v, want 0, 4, []", cfg.WarmWorkerLimit, cfg.MaxActiveWorkers, cfg.Invalid)
	}

	negCfg, err := Load(writeTestEnv(t, "WARM_WORKER_LIMIT=-1\n"))
	if err != nil {
		t.Fatalf("Load(WARM_WORKER_LIMIT=-1) failed: %v", err)
	}
	if negCfg.WarmWorkerLimit != defaultWarmWorkerLimit || len(negCfg.Invalid) != 1 {
		t.Fatalf("expected negative WARM_WORKER_LIMIT to fall back to default, got warm=%d invalid=%v", negCfg.WarmWorkerLimit, negCfg.Invalid)
	}

	zeroMaxCfg, err := Load(writeTestEnv(t, "WARM_WORKER_LIMIT=0\nMAX_ACTIVE_WORKERS=0\n"))
	if err != nil {
		t.Fatalf("Load(MAX_ACTIVE_WORKERS=0) failed: %v", err)
	}
	if zeroMaxCfg.MaxActiveWorkers != defaultMaxActiveWorkers || len(zeroMaxCfg.Invalid) == 0 {
		t.Fatalf("expected MAX_ACTIVE_WORKERS=0 to be rejected, got max=%d invalid=%v", zeroMaxCfg.MaxActiveWorkers, zeroMaxCfg.Invalid)
	}
}
