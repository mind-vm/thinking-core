# thinking-core bench: https://api.eu.edenai.run/v3/

Seed 1 · 24 runs. Tokens are as reported by the endpoint's usage fields. Medians over all runs, failed ones included.

## mistral/zai-glm-5-3-flash@eu

| agent | correct | accuracy | median prompt tok | median completion tok | median turns | median tool calls | median wall s | errors |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| thinking-core | 24/24 | 100% | 2611 | 543 | 2 | 5 | 4.6 | 0 |

### Per task

| task | agent | correct | median prompt tok | median turns |
|---|---|---:|---:|---:|
| lookup | thinking-core | 3/3 | 2035 | 2 |
| overdue_de | thinking-core | 3/3 | 2464 | 2 |
| pro_signups_2025 | thinking-core | 3/3 | 2624 | 2 |
| top_enterprise_h1 | thinking-core | 3/3 | 4177 | 3 |
| manager_march | thinking-core | 3/3 | 4012 | 3 |
| top_feature_march | thinking-core | 3/3 | 2155 | 2 |
| free_api_q2 | thinking-core | 3/3 | 2598 | 2 |
| overdue_enterprise_usage | thinking-core | 3/3 | 4725 | 3 |

