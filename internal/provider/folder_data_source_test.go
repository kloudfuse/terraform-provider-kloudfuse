package provider

import (
	"net/http"
	"os"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

const folderSearchResponse = `[
  {"id": 11, "uid": "ops-root", "title": "Ops", "url": "/grafana/dashboards/f/ops-root/ops", "type": "dash-folder"},
  {"id": 12, "uid": "ops-team-a", "title": "Ops", "url": "/grafana/dashboards/f/ops-team-a/ops", "type": "dash-folder", "folderUid": "team-a"},
  {"id": 13, "uid": "ops-legacy", "title": "Ops Legacy", "url": "/grafana/dashboards/f/ops-legacy/ops-legacy", "type": "dash-folder"},
  {"id": 14, "uid": "sre", "title": "SRE", "url": "/grafana/dashboards/f/sre/sre", "type": "dash-folder"}
]`

func folderRoutes(t *testing.T) map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"/grafana/api/search": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("type") != "dash-folder" {
				t.Errorf("search type = %q", r.URL.Query().Get("type"))
			}
			_, _ = w.Write([]byte(folderSearchResponse))
		},
	}
}

func TestFolderDataSource_UniqueTitle(t *testing.T) {
	srv := fakeServer(t, folderRoutes(t))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(srv.URL) + `
data "kloudfuse_folder" "sre" {
  title = "SRE"
}
`,
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr("data.kloudfuse_folder.sre", "uid", "sre"),
				resource.TestCheckResourceAttr("data.kloudfuse_folder.sre", "id", "14"),
				resource.TestCheckResourceAttr("data.kloudfuse_folder.sre", "parent_uid", ""),
				resource.TestCheckResourceAttr("data.kloudfuse_folder.sre", "url", "/grafana/dashboards/f/sre/sre"),
			),
		}},
	})
}

func TestFolderDataSource_AmbiguousTitle(t *testing.T) {
	srv := fakeServer(t, folderRoutes(t))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(srv.URL) + `
data "kloudfuse_folder" "ops" {
  title = "Ops"
}
`,
			ExpectError: regexp.MustCompile(`2 folders are titled "Ops"`),
		}},
	})
}

func TestFolderDataSource_ParentDisambiguates(t *testing.T) {
	srv := fakeServer(t, folderRoutes(t))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(srv.URL) + `
data "kloudfuse_folder" "ops" {
  title      = "Ops"
  parent_uid = "team-a"
}
`,
			Check: resource.TestCheckResourceAttr("data.kloudfuse_folder.ops", "uid", "ops-team-a"),
		}},
	})
}

func TestFolderDataSource_NotFound(t *testing.T) {
	srv := fakeServer(t, folderRoutes(t))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(srv.URL) + `
data "kloudfuse_folder" "x" {
  title = "op"
}
`,
			ExpectError: regexp.MustCompile(`No folder titled "op"`),
		}},
	})
}

func TestProvider_MissingToken(t *testing.T) {
	t.Setenv(envToken, "")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: `
provider "kloudfuse" {
  url = "https://kfuse.example.com"
}

data "kloudfuse_folder" "x" {
  title = "SRE"
}
`,
			ExpectError: regexp.MustCompile(`Missing Kloudfuse token`),
		}},
	})
}

func TestProvider_BadToken(t *testing.T) {
	srv := fakeServer(t, folderRoutes(t))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: `
provider "kloudfuse" {
  url   = "` + srv.URL + `"
  token = "wrong"
}

data "kloudfuse_folder" "x" {
  title = "SRE"
}
`,
			ExpectError: regexp.MustCompile(`401`),
		}},
	})
}

// TestAccFolderDataSource runs against a real install. Set TF_ACC=1,
// KLOUDFUSE_URL, KLOUDFUSE_TOKEN and KLOUDFUSE_TEST_FOLDER_TITLE (a folder
// that exists there with a unique title).
func TestAccFolderDataSource(t *testing.T) {
	title := os.Getenv("KLOUDFUSE_TEST_FOLDER_TITLE")
	resource.Test(t, resource.TestCase{
		PreCheck: func() {
			testAccPreCheck(t)
			if title == "" {
				t.Skip("KLOUDFUSE_TEST_FOLDER_TITLE not set")
			}
		},
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: `
data "kloudfuse_folder" "x" {
  title = "` + title + `"
}
`,
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttrSet("data.kloudfuse_folder.x", "uid"),
				resource.TestCheckResourceAttrSet("data.kloudfuse_folder.x", "id"),
			),
		}},
	})
}

// The README example as written: url and token come from variables that
// default to null, and both fall back to the environment.
func TestProvider_NullArgumentsFallBackToEnv(t *testing.T) {
	srv := fakeServer(t, folderRoutes(t))
	t.Setenv(envURL, srv.URL)
	t.Setenv(envToken, "test-token")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: `
provider "kloudfuse" {
  url   = var.kloudfuse_url
  token = var.kloudfuse_token
}

variable "kloudfuse_url" {
  type    = string
  default = null
}

variable "kloudfuse_token" {
  type      = string
  sensitive = true
  default   = null
}

data "kloudfuse_folder" "sre" {
  title = "SRE"
}
`,
			Check: resource.TestCheckResourceAttr("data.kloudfuse_folder.sre", "uid", "sre"),
		}},
	})
}

func TestProvider_TokenTrailingNewlineTrimmed(t *testing.T) {
	srv := fakeServer(t, folderRoutes(t))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: `
provider "kloudfuse" {
  url   = "` + srv.URL + `"
  token = "test-token\n"
}

data "kloudfuse_folder" "sre" {
  title = "SRE"
}
`,
			Check: resource.TestCheckResourceAttr("data.kloudfuse_folder.sre", "uid", "sre"),
		}},
	})
}
