# Import a lookup table by its name. The import can't know the file: the first
# apply afterwards uploads `file` and replaces the table's rows, in place.
terraform import kloudfuse_lookup_table.regions regions
