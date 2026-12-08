# atlas.hcl

# Optional cumulative module scope for rebuilding the initial migration chain.
# Leave empty for normal full-schema diffs after the initial migrations exist.
variable "migration_module" {
  type = string
  default = ""
}

# Combined schema from static SQL + GORM
data "external_schema" "gorm" {
  program = [
    "go",
    "run",
    "-mod=mod",
    "./database",
    "-through",
    var.migration_module,
  ]
}

# GORM environment
env "gorm" {
  src = data.external_schema.gorm.url
  dev = "docker://postgres/15/dev?search_path=public"

  migration {
    dir = "file://database/migrations"
    format = "golang-migrate"
  }

  format {
    migrate {
      diff = "{{ sql . \"  \" }}"
    }
  }
}
