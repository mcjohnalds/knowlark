data "terraform_remote_state" "database" {
  backend = "s3"

  config = {
    bucket = format(
      "knowlark-tfstate-%s-%s",
      data.aws_caller_identity.current.account_id,
      data.aws_region.current.region,
    )

    key    = "database.tfstate"
    region = data.aws_region.current.region
  }
}
