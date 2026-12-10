package provider

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// A direct receiver and missing-series setting are written, survive a plan,
// drift when edited in the UI, and import.
func TestAlert_NotificationSettings(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("f1", "Team A")
	cfg := alertConfig(ums.URL(), `
  uid    = "ns"
  title  = "Direct"
  folder = "f1"
  metrics { query = "up" }
  condition { threshold = 1 }
  notification_settings = {
    receiver        = "pager"
    repeat_interval = "4h"
  }
  missing_series_evals_to_resolve = 5
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: checkAlert(ums, "ns", func(main, _ client.AlertRule) error {
					ns, _ := main["notification_settings"].(map[string]any)
					if ns["receiver"] != "pager" || ns["repeat_interval"] != "4h" || main["missingSeriesEvalsToResolve"] != float64(5) {
						return fmt.Errorf("stored %v %v", ns, main["missingSeriesEvalsToResolve"])
					}
					if main.Labels()["pager"] != nil {
						return fmt.Errorf("receiver also a label: %v", main.Labels())
					}
					return nil
				}),
			},
			{Config: cfg, PlanOnly: true},
			{
				PreConfig: func() {
					ums.editAlertRule("ns", func(r client.AlertRule) {
						r["notification_settings"] = map[string]any{"receiver": "other"}
						r["missingSeriesEvalsToResolve"] = 3
					})
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					expectChange("in_sync", false, true),
				}},
				Check: checkAlert(ums, "ns", func(main, _ client.AlertRule) error {
					ns, _ := main["notification_settings"].(map[string]any)
					if ns["receiver"] != "pager" || main["missingSeriesEvalsToResolve"] != float64(5) {
						return fmt.Errorf("not restored %v %v", ns, main["missingSeriesEvalsToResolve"])
					}
					return nil
				}),
			},
			{
				Config: cfg, ResourceName: alertAddr, ImportState: true, ImportStateId: "ns",
				ImportStateCheck: func(states []*terraform.InstanceState) error {
					a := states[0].Attributes
					if a["notification_settings.receiver"] != "pager" || a["notification_settings.repeat_interval"] != "4h" ||
						a["missing_series_evals_to_resolve"] != "5" || a["in_sync"] != "true" {
						return fmt.Errorf("imported %v", a)
					}
					return nil
				},
			},
		},
	})
}

// Grafana reads notification_settings durations back canonical (24h as 1d,
// 90m as 1h30m, 60s as 1m): that isn't drift.
func TestAlert_NotificationSettingsDurationsCanonical(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("f1", "Team A")
	cfg := alertConfig(ums.URL(), `
  uid    = "nsd"
  title  = "Direct"
  folder = "f1"
  metrics { query = "up" }
  condition { threshold = 1 }
  notification_settings = {
    receiver        = "pager"
    group_wait      = "60s"
    group_interval  = "90m"
    repeat_interval = "24h"
  }
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check:  resource.TestCheckResourceAttr(alertAddr, "in_sync", "true"),
			},
			{Config: cfg, PlanOnly: true},
			{
				Config: cfg, ResourceName: alertAddr, ImportState: true, ImportStateId: "nsd",
				ImportStateCheck: func(states []*terraform.InstanceState) error {
					a := states[0].Attributes
					if a["notification_settings.repeat_interval"] != "1d" || a["notification_settings.group_interval"] != "1h30m" ||
						a["in_sync"] != "true" {
						return fmt.Errorf("imported %v", a)
					}
					return nil
				},
			},
		},
	})
}

func TestAlert_NotificationSettingsDurationInvalid(t *testing.T) {
	ums := newFakeUMS(t)
	ums.addFolder("f1", "Team A")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: alertConfig(ums.URL(), `
  uid    = "nsx"
  title  = "Direct"
  folder = "f1"
  metrics { query = "up" }
  condition { threshold = 1 }
  notification_settings = {
    receiver        = "pager"
    repeat_interval = "1.5h"
  }
`),
			ExpectError: regexp.MustCompile(`"1.5h" isn.t a duration`),
		}},
	})
}
