# Dubias 降智检测

手动检测和自动检测使用官方 Go SDK `github.com/Ikaleio/dubias/sdk/go`。

## 请求与评分

通过 `GenerateChallenges(3)` 生成三道语言、措辞和数量随机的题目，沿用目标账号自己的 OAuth / Setup Token 凭据、代理及 Codex 模板逐次请求，再把回答和各自的 `expected_count` 交给 SDK `Analyze` 在本机评分。采样按顺序执行，单个模型整轮最多 120 秒，取消会中止进行中的请求和后续采样。每轮最多产生三次上游请求，消耗账号额度。

这里使用 `Analyze`，因为 SDK `Detect` 的标准 API Key 请求方式不能直接替代现有的账号原生 OAuth 请求。检测不经过 Dubias 的公共 API 代理，账号凭据只用于现有上游请求。公网访问仅用于下载公开参考数据及其目录。

## 判定与自动调度

- 三份有效回答、校准有效、库内分类置信度至少 90%，且预测身份与目标一致：`normal`。
- 上述条件下预测身份不同：`degraded`，按原设置暂停该账号，到期复检。
- 部分有效回答或置信度不足：`uncertain`，不新封锁、不提前解除已有封锁。
- 无法评分、不像模型输出、数据加载失败、请求失败：`failed`，不新封锁、不解封。
- 只有 `normal` 才提前解除本功能写入的封锁；其它子系统的封锁保持原规则，到期仍按临时停调时限自然失效。

Dubias 当前将 `gpt-6-astra` 与 `gpt-6.1-sol` 合并为 `gpt-6-astra` 身份（显示名 `gpt-6-astra/6.1-sol`）。两者均可发起检测；命中共享身份时报告 `uncertain / shared_fingerprint_class`，不能据此证明具体版本。适配器只在目录明确标明合并身份且没有独立 `gpt-6.1-sol` 类时启用此映射。

置信度是参考库内的相对概率，不是模型身份的证明，也不直接测量推理能力。参考库以外的模型仍可能命中已知类别，建议复测并结合其它证据。

## 模型库与缓存

检测模型库和版本来自 Dubias，手动选项只显示该账号真实模型列表与 Dubias 可识别模型的交集。自动检测对全局选中的模型逐账号过滤，不支持的模型记录为 skipped 且不发请求；全部跳过时不新增或提前解除封锁。账号模型发现失败时停止探测，不回落到全局默认列表。模型别名按照账号配置解析到真实上游模型后发送和评分。

打票功能继续使用其原有 ModelTrace 指纹库。两个功能的模型库独立管理。

SDK 默认依次尝试 `https://lm.ikale.io/data/` 和 `https://cdn.jsdmirror.com/npm/lmfpd-data@latest/`，下载检测参数并缓存。首次运行需要能访问其中一个数据源。默认缓存位于系统用户缓存目录下的 `sub4api/dubias/`，包括 SDK 的 `data.bin` 与模型目录 `catalog.json`；容器应将此目录挂载到持久卷。

检测器在进程内复用，每小时重新加载一次；SDK 对磁盘缓存按默认 24 小时 TTL 在后台检查更新，下载的新版本于下一次加载使用。目录必须与检测器的 `built_at` 一致，否则拒绝切换。已有内存快照在更新失败时继续使用。手动「更新指纹库」会等待新数据下载，失败则报错并保留旧快照。

可选环境变量：

| 变量 | 用途 |
| --- | --- |
| `SUB4API_DUBIAS_CACHE_DIR` | 自定义持久缓存目录 |
| `SUB4API_DUBIAS_DATA_DIR` | 只读本地数据目录，包含同一版本的 `unified_bank.json` 和 `shared_detector.bin`；设置后完全离线加载 |

保存自动检测设置只检查间隔、模型名称格式和重复项，不访问公网；运行时在发送请求前检查模型是否仍在当前 Dubias 目录内。

## 验证

常规测试使用模拟评分器和模拟上游，不下载数据、不消耗账号额度。SDK 真实数据烟雾测试可通过以下命令启用：

```sh
cd backend
SUB4API_DUBIAS_TEST_DATA_DIR=/path/to/dubias/data go test ./internal/service -run TestCodexDubiasSDKReferenceData -v
```

[官方 SDK 文档](https://lm.ikale.io/docs/sdk/) · [API 文档](https://lm.ikale.io/docs/sdk/api/) · [参考数据与缓存](https://lm.ikale.io/docs/sdk/data/)
