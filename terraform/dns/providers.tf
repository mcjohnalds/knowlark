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
    role_arn = "arn:aws:iam::409334765708:role/knowlark-ci"
  }

  default_tags {
    tags = {
      project = "knowlark"
    }
  }
}
