# thinking-core bench: https://api.eu.edenai.run/v3/

Seed 1 · 24 runs. Tokens are as reported by the endpoint's usage fields. Medians over all runs, failed ones included.

## gpt-oss-20b@eu

| agent | correct | accuracy | median prompt tok | median completion tok | median turns | median tool calls | median wall s | errors |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| thinking-core | 19/24 | 79% | 3208 | 1239 | 3 | 3 | 8.1 | 5 |

### Per task

| task | agent | correct | median prompt tok | median turns |
|---|---|---:|---:|---:|
| lookup | thinking-core | 2/3 | 3150 | 3 |
| overdue_de | thinking-core | 3/3 | 3390 | 3 |
| pro_signups_2025 | thinking-core | 3/3 | 3123 | 3 |
| top_enterprise_h1 | thinking-core | 1/3 | 3285 | 3 |
| manager_march | thinking-core | 2/3 | 3240 | 3 |
| top_feature_march | thinking-core | 3/3 | 3168 | 3 |
| overdue_enterprise_usage | thinking-core | 2/3 | 3324 | 3 |
| free_api_q2 | thinking-core | 3/3 | 3279 | 3 |

