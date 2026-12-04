# Rates are whole micro-cents per token: $3 per million tokens is 300.

# A model Kloudfuse has no built-in price for. Its pattern defaults to the
# name, so it matches "my-internal-model" and "my-internal-model-2025-01".
resource "kloudfuse_llm_model_price" "internal" {
  model_name       = "my-internal-model"
  input_per_token  = 100
  output_per_token = 400
}

# Replace the built-in price of a model (a negotiated discount). Destroying
# it brings the built-in price back.
resource "kloudfuse_llm_model_price" "gpt4o" {
  model_name            = "gpt-4o"
  match_pattern         = "gpt-4o"
  input_per_token       = 200
  output_per_token      = 800
  cache_read_per_token  = 100
  cache_write_per_token = 0
}
