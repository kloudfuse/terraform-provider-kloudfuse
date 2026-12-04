# Import a RUM custom facet by its json path, "<application>:<path>" ("*" as
# the application for a global facet). The ID is split at the first ":".
terraform import kloudfuse_rum_custom_facet.city 'shop:context.work.city'
terraform import kloudfuse_rum_custom_facet.plan '*:usr.plan'
