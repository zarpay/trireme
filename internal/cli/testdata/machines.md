# Sandbox sizes: CPU, memory, disk

> The four sandbox sizes with their vCPU, RAM, disk and price per hour, how to pick one, and what every sandbox can do: root, Docker, systemd, no GPU.

Pick a size with `--type` when you create a sandbox. Without `--type`, you get `default` (the medium size).

| Size | Per hour | CPU | RAM | Disk |
| - | - | - | - | - |
| `small` | **\$0.018** | 2 vCPU | 4 GB | 51 GB |
| `default` | **\$0.036** | 4 vCPU | 8 GB | 51 GB |
| `large` (\$100+ plan) | **\$0.072** | 8 vCPU | 16 GB | 111 GB |
| `xlarge` (\$250+ plan) | **\$0.200** | 16 vCPU | 32 GB | 251 GB |

> [!NOTE]
>
> `large` needs the \$100 plan or higher. `xlarge` needs the \$250 plan or higher. Accounts from before the plan change of December 2026 keep `large` on any plan, and `xlarge` on the \$100 plan or higher. Read [Pricing](https://docs.boat.dev/pricing.md#what-each-plan-unlocks).

