//go:build live

package autoscaler

import (
	"os"
	"sync"
	"testing"
	"time"

	"github.com/hayone1/contabo-cloud-controller-manager/api/v1alpha1"
	"github.com/hayone1/contabo-cloud-controller-manager/internal/contabo"
)

// TestLiveClaimRace lets 2 clusters claim the only free server of the pool at
// the same moment, 3 times. The test changes the tags and the display name of
// the server. The test stops before the provider would install the server. Run
// the test with the 4 CONTABO_* variables and with exactly 1 free server:
//
//	go test -tags live -run TestLiveClaimRace -v ./internal/autoscaler
func TestLiveClaimRace(t *testing.T) {
	api, err := contabo.New(contabo.Options{
		APIURL: "https://api.contabo.com", AuthURL: "https://auth.contabo.com/auth/realms/contabo/protocol/openid-connect/token",
		Credentials: contabo.Credentials{
			ClientID: os.Getenv("CONTABO_CLIENT_ID"), ClientSecret: os.Getenv("CONTABO_CLIENT_SECRET"),
			APIUser: os.Getenv("CONTABO_API_USER"), APIPassword: os.Getenv("CONTABO_API_PASSWORD"),
		},
		MaxRetries: 3, UserAgent: "contabo-autoscaler-provider/live-test",
	})
	if err != nil {
		t.Fatal(err)
	}
	for round := range 3 {
		envs := []*env{newEnv(t, "race-a", nil, nil), newEnv(t, "race-b", nil, nil)}
		for _, e := range envs {
			e.r.API, e.r.Now = api, time.Now
		}
		phases := make([]v1alpha1.ContaboMachineStatus, len(envs))
		var wg sync.WaitGroup
		for i, e := range envs {
			name := e.machine().Name
			wg.Go(func() {
				for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(time.Second) {
					m, err := e.once(name)
					if err != nil {
						t.Log(e.r.Config.Cluster, err)
					}
					phases[i] = m.Status
					if p := m.Status.Phase; p == v1alpha1.PhasePreparing || p == v1alpha1.PhaseFailed {
						return
					}
				}
			})
		}
		wg.Wait()
		winners := 0
		for i, s := range phases {
			t.Logf("round %d, %s: phase %s, server %d, %s", round, envs[i].r.Config.Cluster, s.Phase, s.InstanceID, s.Message)
			if s.Phase == v1alpha1.PhasePreparing {
				winners++
				if err := envs[i].r.markFree(t.Context(), s.InstanceID); err != nil {
					t.Error(err)
				}
			}
		}
		if winners != 1 {
			t.Fatalf("want exactly 1 winner, got %d", winners)
		}
	}
}
