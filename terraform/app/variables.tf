variable "region" {
  type = string
}

variable "zone_name" {
  type    = string
  default = "sandbox.adowen.com"
}

variable "domain_name" {
  type    = string
  default = "knowlark.sandbox.adowen.com"
}

variable "enable_indexing" {
  type    = bool
  default = false
}
