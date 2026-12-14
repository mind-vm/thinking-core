# thinking-core bench: https://api.eu.edenai.run/v3/

Seed 1 · 24 runs. Tokens are as reported by the endpoint's usage fields. Medians over all runs, failed ones included.

## gpt-oss-120b@eu

| agent | correct | accuracy | median prompt tok | median completion tok | median turns | median tool calls | median wall s | errors |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| thinking-core | 22/24 | 92% | 1062 | 680 | 1 | 5 | 3.3 | 0 |

### Per task

| task | agent | correct | median prompt tok | median turns |
|---|---|---:|---:|---:|
| lookup | thinking-core | 2/3 | 2051 | 2 |
| overdue_de | thinking-core | 3/3 | 1013 | 1 |
| pro_signups_2025 | thinking-core | 3/3 | 3306 | 3 |
| top_enterprise_h1 | thinking-core | 3/3 | 2322 | 2 |
| manager_march | thinking-core | 3/3 | 1034 | 1 |
| top_feature_march | thinking-core | 2/3 | 2339 | 2 |
| free_api_q2 | thinking-core | 3/3 | 2520 | 2 |
| overdue_enterprise_usage | thinking-core | 3/3 | 1062 | 1 |

