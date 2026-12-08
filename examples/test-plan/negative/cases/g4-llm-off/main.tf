terraform {
  required_providers {
    kloudfuse = { source = "kloudfuse/kloudfuse" }
  }
}

provider "kloudfuse" {}

resource "kloudfuse_llm_model_price" "gated" {
  model_name       = "tp-gated"
  input_per_token  = 1
  output_per_token = 1
}
