# thinking-core bench: https://api.eu.edenai.run/v3/

Seed 1 · 24 runs. Tokens are as reported by the endpoint's usage fields. Medians over all runs, failed ones included.

## flexai/Qwen3.6-35B-A3B-FP8@eu

| agent | correct | accuracy | median prompt tok | median completion tok | median turns | median tool calls | median wall s | errors |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| thinking-core | 24/24 | 100% | 2560 | 446 | 2 | 43 | 4.6 | 0 |

### Per task

| task | agent | correct | median prompt tok | median turns |
|---|---|---:|---:|---:|
| lookup | thinking-core | 3/3 | 2159 | 2 |
| overdue_de | thinking-core | 3/3 | 2501 | 2 |
| pro_signups_2025 | thinking-core | 3/3 | 993 | 1 |
| top_enterprise_h1 | thinking-core | 3/3 | 2834 | 2 |
| top_feature_march | thinking-core | 3/3 | 2304 | 2 |
| manager_march | thinking-core | 3/3 | 2611 | 2 |
| free_api_q2 | thinking-core | 3/3 | 2649 | 2 |
| overdue_enterprise_usage | thinking-core | 3/3 | 3322 | 2 |

