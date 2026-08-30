variable "domain" {
  type = string
}

variable "enable_api_gateway_domain" {
  type    = bool
  default = false
}

variable "enable_bucket_expiry" {
  type    = bool
  default = false
}

variable "enable_cdn" {
  type    = bool
  default = false
}

variable "enable_deletion_protection" {
  type    = bool
  default = false
}

variable "enable_indexing" {
  type = bool
}

variable "enable_ses_alerts" {
  type    = bool
  default = false
}

variable "zone_name" {
  type = string
}
