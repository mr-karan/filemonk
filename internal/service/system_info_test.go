package service

import (
	"testing"

	"github.com/mr-karan/filemonk/internal/config"
)

func TestDescribeSystemShowsMetricsAddress(t *testing.T) {
	for addr, want := range map[string]string{
		"":               "the public server",
		"127.0.0.1:9100": "127.0.0.1:9100",
	} {
		cfg := &config.Config{}
		cfg.Features.MetricsAddr = addr
		var got string
		for _, section := range DescribeSystem(cfg).Sections {
			for _, item := range section.Items {
				if item.Key == "features.metrics_addr" {
					got = item.Value
				}
			}
		}
		if got != want {
			t.Errorf("metrics_addr %q is shown as %q, want %q", addr, got, want)
		}
	}
}
