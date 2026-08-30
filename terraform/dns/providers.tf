provider "aws" {
  default_tags {
    tags = {
      project = "knowlark"
    }
  }
}

provider "aws" {
  alias = "sandbox"

  assume_role {
    role_arn = var.sandbox_ci_role
  }

  default_tags {
    tags = {
      project = "knowlark"
    }
  }
}
