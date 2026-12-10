# Import a RUM application by its id...
terraform import kloudfuse_rum_application.shop 3f2b1c9e-8a4d-4e6f-9b1a-2c3d4e5f6a7b

# ...or by its name (an ID that isn't a UUID is taken as a name; it must be
# unique).
terraform import kloudfuse_rum_application.shop shop
