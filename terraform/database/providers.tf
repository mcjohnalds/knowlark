provider "aws" {
  default_tags {
    tags = {
      project   = "knowlark"
      workspace = terraform.workspace
    }
  }
}
