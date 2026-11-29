# thinking-core bench: https://api.eu.edenai.run/v3/

Seed 1 · 120 runs. Tokens are as reported by the endpoint's usage fields. Medians over all runs, failed ones included.

## vertex/gemini-3.5-flash-lite@eu

| agent | correct | accuracy | median prompt tok | median completion tok | median turns | median tool calls | median wall s | errors |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| thinking-core | 24/24 | 100% | 2656 | 552 | 2 | 6 | 2.4 | 0 |
| tool-calling | 3/24 | 12% | 45543 | 202 | 4 | 8 | 2.9 | 5 |
| script | 24/24 | 100% | 950 | 400 | 1 | 5.5 | 1.3 | 0 |
| state | 24/24 | 100% | 979 | 377 | 1 | 4.5 | 1.3 | 0 |
| data | 24/24 | 100% | 998 | 353 | 1 | 5.5 | 1.4 | 0 |

### Per task

| task | agent | correct | median prompt tok | median turns |
|---|---|---:|---:|---:|
| lookup | thinking-core | 3/3 | 2233 | 2 |
| lookup | tool-calling | 3/3 | 1023 | 2 |
| lookup | script | 3/3 | 929 | 1 |
| lookup | state | 3/3 | 958 | 1 |
| lookup | data | 3/3 | 964 | 1 |
| overdue_de | thinking-core | 3/3 | 2503 | 2 |
| overdue_de | tool-calling | 0/3 | 233596 | 20 |
| overdue_de | script | 3/3 | 937 | 1 |
| overdue_de | state | 3/3 | 966 | 1 |
| overdue_de | data | 3/3 | 972 | 1 |
| pro_signups_2025 | thinking-core | 3/3 | 2522 | 2 |
| pro_signups_2025 | tool-calling | 0/3 | 7727 | 3 |
| pro_signups_2025 | script | 3/3 | 920 | 1 |
| pro_signups_2025 | state | 3/3 | 949 | 1 |
| pro_signups_2025 | data | 3/3 | 955 | 1 |
| top_enterprise_h1 | thinking-core | 3/3 | 2868 | 2 |
| top_enterprise_h1 | tool-calling | 0/3 | 757233 | 17 |
| top_enterprise_h1 | script | 3/3 | 981 | 1 |
| top_enterprise_h1 | state | 3/3 | 1010 | 1 |
| top_enterprise_h1 | data | 3/3 | 1016 | 1 |
| manager_march | thinking-core | 3/3 | 2696 | 2 |
| manager_march | tool-calling | 0/3 | 46943 | 4 |
| manager_march | script | 3/3 | 963 | 1 |
| manager_march | state | 3/3 | 992 | 1 |
| manager_march | data | 3/3 | 998 | 1 |
| top_feature_march | thinking-core | 3/3 | 2432 | 2 |
| top_feature_march | tool-calling | 0/3 | 34229 | 2 |
| top_feature_march | script | 3/3 | 935 | 1 |
| top_feature_march | state | 3/3 | 964 | 1 |
| top_feature_march | data | 3/3 | 970 | 1 |
| free_api_q2 | thinking-core | 3/3 | 2791 | 2 |
| free_api_q2 | tool-calling | 0/3 | 36916 | 4 |
| free_api_q2 | script | 3/3 | 981 | 1 |
| free_api_q2 | state | 3/3 | 1010 | 1 |
| free_api_q2 | data | 3/3 | 1016 | 1 |
| overdue_enterprise_usage | thinking-core | 3/3 | 4208 | 3 |
| overdue_enterprise_usage | tool-calling | 0/3 | 249901 | 20 |
| overdue_enterprise_usage | script | 3/3 | 997 | 1 |
| overdue_enterprise_usage | state | 3/3 | 1026 | 1 |
| overdue_enterprise_usage | data | 3/3 | 1032 | 1 |

