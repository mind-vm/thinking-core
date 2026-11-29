# thinking-core bench: https://api.eu.edenai.run/v3/

Seed 1 · 120 runs. Tokens are as reported by the endpoint's usage fields. Medians over all runs, failed ones included.

## flexai/Qwen3.6-35B-A3B-FP8@eu

| agent | correct | accuracy | median prompt tok | median completion tok | median turns | median tool calls | median wall s | errors |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| thinking-core | 24/24 | 100% | 2562 | 426 | 2 | 43 | 6.3 | 0 |
| tool-calling | 17/24 | 71% | 76529 | 7698 | 5 | 9.5 | 139.8 | 1 |
| script | 23/24 | 96% | 913 | 382 | 1 | 26.5 | 5.0 | 0 |
| state | 24/24 | 100% | 940 | 403 | 1 | 26.5 | 4.8 | 0 |
| data | 24/24 | 100% | 946 | 400 | 1 | 10 | 5.0 | 0 |

### Per task

| task | agent | correct | median prompt tok | median turns |
|---|---|---:|---:|---:|
| lookup | thinking-core | 3/3 | 2159 | 2 |
| lookup | tool-calling | 3/3 | 1888 | 2 |
| lookup | script | 3/3 | 893 | 1 |
| lookup | state | 3/3 | 920 | 1 |
| lookup | data | 3/3 | 926 | 1 |
| overdue_de | thinking-core | 3/3 | 2464 | 2 |
| overdue_de | tool-calling | 2/3 | 51197 | 5 |
| overdue_de | script | 3/3 | 900 | 1 |
| overdue_de | state | 3/3 | 927 | 1 |
| overdue_de | data | 3/3 | 933 | 1 |
| pro_signups_2025 | thinking-core | 3/3 | 993 | 1 |
| pro_signups_2025 | tool-calling | 3/3 | 11220 | 3 |
| pro_signups_2025 | script | 3/3 | 884 | 1 |
| pro_signups_2025 | state | 3/3 | 911 | 1 |
| pro_signups_2025 | data | 3/3 | 917 | 1 |
| top_enterprise_h1 | thinking-core | 3/3 | 2914 | 2 |
| top_enterprise_h1 | tool-calling | 3/3 | 137681 | 9 |
| top_enterprise_h1 | script | 3/3 | 943 | 1 |
| top_enterprise_h1 | state | 3/3 | 970 | 1 |
| top_enterprise_h1 | data | 3/3 | 976 | 1 |
| manager_march | thinking-core | 3/3 | 2714 | 2 |
| manager_march | tool-calling | 1/3 | 68761 | 5 |
| manager_march | script | 3/3 | 926 | 1 |
| manager_march | state | 3/3 | 953 | 1 |
| manager_march | data | 3/3 | 959 | 1 |
| top_feature_march | thinking-core | 3/3 | 2318 | 2 |
| top_feature_march | tool-calling | 0/3 | 131803 | 3 |
| top_feature_march | script | 3/3 | 899 | 1 |
| top_feature_march | state | 3/3 | 926 | 1 |
| top_feature_march | data | 3/3 | 932 | 1 |
| free_api_q2 | thinking-core | 3/3 | 2633 | 2 |
| free_api_q2 | tool-calling | 2/3 | 98118 | 5 |
| free_api_q2 | script | 2/3 | 944 | 1 |
| free_api_q2 | state | 3/3 | 971 | 1 |
| free_api_q2 | data | 3/3 | 2466 | 2 |
| overdue_enterprise_usage | thinking-core | 3/3 | 2826 | 2 |
| overdue_enterprise_usage | tool-calling | 3/3 | 168656 | 10 |
| overdue_enterprise_usage | script | 3/3 | 959 | 1 |
| overdue_enterprise_usage | state | 3/3 | 986 | 1 |
| overdue_enterprise_usage | data | 3/3 | 992 | 1 |

