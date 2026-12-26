//go:build integration

package bus_test

import (
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
	"testing"
)

func TestDurableTopology(t *testing.T) {
	s := testkit.Server(t)
	for range 2 {
		g := testkit.Connect(t, s.ClientURL(), "game")
		e := testkit.Connect(t, s.ClientURL(), "engine")
		if len(g.Consumers) != 2 || len(e.Consumers) != 4 {
			t.Fatal("consumers missing")
		}
		for k, c := range e.Consumers {
			info, err := c.Info(t.Context())
			testkit.Must(t, err)
			if info.Config.FilterSubject != bus.JobSubject[k] || info.Config.Durable == "" {
				t.Fatal("unsafe consumer")
			}
		}
		g.NC.Close()
		e.NC.Close()
	}
}
