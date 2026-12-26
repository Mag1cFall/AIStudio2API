package app

import (
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

func TestNeonHedgeDelay(t *testing.T) {
	const model = "gemini-4-neon"
	const channel = "playground"
	for _, tc := range []struct {
		name, model, channel string
		samples              int
		wait, want           time.Duration
		enabled              bool
	}{
		{"new installation", model, channel, 0, 0, 30 * time.Second, true},
		{"cold long tail", model, channel, 19, 272 * time.Second, 30 * time.Second, true},
		{"established long tail", model, channel, 20, 272 * time.Second, 30 * time.Second, true},
		{"fast floor", model, channel, 20, 5 * time.Second, 30 * time.Second, true},
		{"in range", model, channel, 20, 32 * time.Second, 30 * time.Second, true},
		{"other model cold", "gemini-helium", channel, 19, 4 * time.Second, 4 * time.Second, false},
		{"other model warm", "gemini-helium", channel, 20, 100 * time.Second, 100 * time.Second, true},
		{"other channel cold", model, "interaction", 5, 22 * time.Second, 22 * time.Second, false},
		{"other channel warm", model, "interaction", 20, 122 * time.Second, 122 * time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stats := newFirstEventStats()
			svc := trackedService{requests: &requestRegistry{firstEvents: stats}}
			svc.firstEventPolicy.Store(&firstEventPolicy{neonAdaptive: true, neonHedgeAfter: 30 * time.Second, hedgeAuto: true})
			for i := 0; i < tc.samples; i++ {
				stats.observe(tc.model, tc.channel, time.Now(), tc.wait)
			}
			stats.observe(tc.model, tc.channel, time.Now().Add(-25*time.Hour), 10*time.Minute)
			delay, ok := svc.hedgeDelay(tc.model, tc.channel, svc.currentFirstEventPolicy())
			if delay != tc.want || ok != tc.enabled {
				t.Fatalf("delay=%v enabled=%v, want %v/%v", delay, ok, tc.want, tc.enabled)
			}
			if p95, n := stats.p95(tc.model, tc.channel, time.Now()); p95 != tc.wait || n != tc.samples {
				t.Fatalf("unexpected raw data %v/%d", p95, n)
			}
		})
	}
}

// 用含快速请求和长尾的少量首事件样本回放决策。这里只检查是否可尝试备用请求，
// 不假设备用一方的耗时、上游配额或可用槽位。
func TestNeonHedgeReplay(t *testing.T) {
	const model = "gemini-4-neon"
	const channel = "playground"
	stats := newFirstEventStats()
	svc := trackedService{requests: &requestRegistry{firstEvents: stats}}
	svc.firstEventPolicy.Store(&firstEventPolicy{neonAdaptive: true, neonHedgeAfter: 30 * time.Second, hedgeAuto: true, hedgeModels: []string{model}})
	waits := []time.Duration{6300, 175000, 137000, 10900, 30000, 272000}
	opportunities := 0
	for _, ms := range waits {
		delay, enabled := svc.hedgeDelay(model, channel, svc.currentFirstEventPolicy())
		if !enabled || delay != 30*time.Second {
			t.Fatalf("unexpected delay: %s (%v)", delay, enabled)
		}
		if ms*time.Millisecond > delay {
			opportunities++
		}
		stats.observe(model, channel, time.Now(), ms*time.Millisecond)
	}
	if opportunities != 3 {
		t.Fatalf("unexpected opportunities %d", opportunities)
	}
	t.Logf("%d observations, %d strictly over the cold-start delay, %d at the threshold", len(waits), opportunities, 1)
}

// TestNeonHedgeWithUploadedFile 验证附件失效使用原始 p95，备用请求沿用上传账户。
func TestNeonHedgeWithUploadedFile(t *testing.T) {
	const model = "gemini-4-neon"
	const channel = aistudio.ChannelPlayground
	stats := newFirstEventStats()
	svc := trackedService{requests: &requestRegistry{firstEvents: stats}}
	svc.firstEventPolicy.Store(&firstEventPolicy{neonAdaptive: true, neonHedgeAfter: 30 * time.Second, hedgeAuto: true})
	for range firstEventMinSamples {
		stats.observe(model, string(channel), time.Now(), 2*time.Minute)
	}
	if delay, enabled := svc.hedgeDelay(model, string(channel), svc.currentFirstEventPolicy()); !enabled || delay != 30*time.Second {
		t.Fatalf("unexpected hedge delay %v (enabled=%v)", delay, enabled)
	}
	if wait := svc.mediaStallWait(model, channel); wait != 2*time.Minute {
		t.Fatalf("media stall wait = %v, want the original p95", wait)
	}
	selection := aistudio.AccountSelection{ResourceID: "files/test"}
	choices := svc.hedgeSelections(selection, "uploader", true, nil)
	if len(choices) != 1 || !choices[0].allowBusy || choices[0].selection.AccountID != "uploader" || choices[0].selection.ResourceID != selection.ResourceID {
		t.Fatal("a file-bound hedge must reuse the uploading account and resource")
	}
}

func TestNeonHedgeRespectsUserPolicy(t *testing.T) {
	const model = "gemini-4-neon"
	svc := new(trackedService)
	if _, ok := svc.hedgeDelay(model, "playground", svc.currentFirstEventPolicy()); ok {
		t.Fatal("hedging must stay opt-in")
	}
	svc.firstEventPolicy.Store(&firstEventPolicy{neonAdaptive: true, neonHedgeAfter: 30 * time.Second, hedgeAfter: 75 * time.Second, hedgeModels: []string{model}})
	if d, ok := svc.hedgeDelay(model, "playground", svc.currentFirstEventPolicy()); !ok || d != 75*time.Second {
		t.Fatal("manual delay changed")
	}
	if !svc.canHedge(aistudio.GenerateRequest{}, false, model) || svc.canHedge(aistudio.GenerateRequest{}, false, "gemini-helium") || svc.canHedge(aistudio.GenerateRequest{Background: true}, false, model) || svc.canHedge(aistudio.GenerateRequest{}, true, model) {
		t.Fatal("scope changed")
	}
}
