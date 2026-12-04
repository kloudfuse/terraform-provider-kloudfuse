# A browser application. Its id and client_token configure the RUM SDK.
resource "kloudfuse_rum_application" "shop" {
  name = "shop"
  type = "web"
}

# A mobile application that doesn't keep client IP addresses.
resource "kloudfuse_rum_application" "shop_ios" {
  name              = "shop-ios"
  type              = "ios"
  collect_client_ip = false
}

output "shop_rum_sdk" {
  value = {
    applicationId = kloudfuse_rum_application.shop.id
    clientToken   = kloudfuse_rum_application.shop.client_token
  }
}
