# Import a favorite facet by "<display_name>::<group>". The ID is split at the
# last "::", so the display name may contain "::" but the group may not.
terraform import kloudfuse_favorite_facet.pod 'Pod::Kubernetes'
