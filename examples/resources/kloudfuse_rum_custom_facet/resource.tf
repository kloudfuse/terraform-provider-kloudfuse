resource "kloudfuse_rum_application" "shop" {
  name = "shop"
  type = "web"
}

# A facet of the shop application's events: context.work.city.
resource "kloudfuse_rum_custom_facet" "city" {
  application   = kloudfuse_rum_application.shop.name
  path          = "context.work.city"
  friendly_name = "City"
}

# A facet of every application's events ("*").
resource "kloudfuse_rum_custom_facet" "plan" {
  application   = "*"
  path          = "usr.plan"
  friendly_name = "Plan"
}
