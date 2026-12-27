# 宿主与适配器契约

## Session 与所有权

根包 `astral` 提供 `NewSession(ctx, Config, SessionOptions)` 和 `OpenSession(ctx, Config, id)`。Store 和一个估算器（`EstimateTokens` 或 `EstimateTokensReadOnly`）必填。新 Session 需要 Config.Model 或有效 Config.Selection；冷 OpenSession 不需要初始模型；Memory、SQLite 和 PostgreSQL 共用同一执行循环。Host 负责同一 ID 的唯一活动句柄与跨进程所有权。Store 乐观 CAS 拒绝冲突写入，但不能撤销已经执行的外部动作。

一个 Session 同时拥有一个 Run 或维护操作。冲突返回 ErrBusy。Fork 在固定、已提交的完整历史边界工作，不改变 Parent 的执行状态。OpenSession 只恢复已提交事实，不扫描环境、重放流、重启模型或恢复退避计时。

Run 接受成功后使用 Session 自己的生命周期。提交请求的取消不取消 Run；Run.Wait(ctx) 只取消等待，Session.Cancel / Run.Cancel 才取消执行。Compact 是同步维护操作，其调用 Context 可取消；HTTP Host 应使用服务生命周期执行它。Session.Close 取消并等待 Run、维护和 Fork，释放上下文缓存，最后关闭订阅。超时后可以再次 Close。Host 在 Session 结束后关闭 Store、Model、Backend 和 ToolSet。

回调必须响应 Context；Go 无法强制终止不配合取消的回调。

## 输入接收与执行

- Prompt 要求空闲且协议完整，接收与 Run 开始记录一起提交。Busy 不接收新 ID。
- Steer 和 FollowUp 只入队。活跃 Run 自然读取队列；空闲时需要显式 Continue。
- Continue 不制造消息；可处理首条排队输入、继续未完成模型工作或恢复工具批次，无工作返回 ErrNotContinuable。
- InjectContext 接收被动 Context；空闲维护及 Run 结束时分批应用积压，并可触发现有自动压缩，不启动主模型循环。预算、取消或摘要失败时保留尚未提交的 pending 输入，重试复用同一输入 ID。
- Cancel 和失败保留未消费队列，不自行继续。一次 EndRun 控制完成后，Core 为已排队的独立输入开始新 Run。

Input 要求调用方提供稳定 ID。未提供 Digest 时 Core 对消息与附带 Context 的规范化 JSON 计算摘要；提供 Digest 时它代表冻结前的原始业务提交。Host 必须诚实计算摘要，并在重读附件、生成时间戳之前调用 LookupInput。相同 ID、Kind、Digest 返回既有回执，重复 Prompt 的 Run 为 nil。不同内容或 Kind 返回 ErrConflict，即使会话正在运行也先进行此查询。

InputReceipt 保存第一次的 InputRecord、AcceptedAt、pending/applied/cleared 状态和驱动消息 EntryID。载荷不会因后续重试改变。索引与接收、消费、清除记录在同一个 Store 事务中更新。Host 不保存输入状态镜像，也不通过扫描历史补回执。业务事件路由和出站发送回执仍由 Host 管理。

Input.Contexts 与 Message 整体接收、整体应用。Steer 优先，默认每个边界选择一组，MaxSteeringPerTurn 允许 1–16；FollowUp 在自然结束时选一组。被动 Context 每个边界最多选择 64 组。选择范围有限且固定，期间新到输入留给下一边界。清除只影响驱动输入，不删除独立被动 Context。选中的完整候选放不下时整体失败，不先应用其中一部分。

## 统一准备与压缩

每个普通轮次使用 prepareStep：

1. 在短锁内复制分支与配置、读取选中输入，不消费。
2. 在锁外解析模型并调用 CollectContext，把最新环境、旧上下文和选中输入组成完整候选，再估算输入和判断压缩。
3. 必要时只对已提交旧历史生成摘要草稿，每次准备最多一次。待投递输入不进入该摘要。自动压缩根据剩余空间收缩近期保留目标。
4. 摘要完成后再次调用只读 CollectContext，取得压缩后的完整最新环境。被动维护可以跳过普通扫描，但发生压缩后必须重新采集。
5. 按“摘要与保留历史 → 被动 Context → 最新环境 → 驱动组”形成候选，检查完整协议、Token 和字节预算。
6. 重新加锁验证分支 Head 和输入仍处于 pending，原子提交摘要、Context、输入与消费事实，随后调用模型。

队列或尝试审计引起的版本增加可以使用最新版本提交；准备至冻结期间拒绝 SelectModel；其他分支变化返回 ErrConflict，被清除的输入不能应用。Model / Computer I/O 不持有 Session 锁或数据库事务。上下文采集、最终预算或提交失败不会改变旧有效上下文；未提交摘要在重启后可以重算。提交成功而回执丢失，通过稳定 Commit ID 确认。

CollectContext 接收 SessionID、Reason、CompactionID 和 Context 视图，返回独立消息。Host 负责发现、权限、指纹及相对当前分支的去重。新 CompactionID 要重新收集完整快照；Core 不把它当作持久待完成任务。动态环境应使用 RoleUser 普通 Context，SystemPrompt 仅放稳定规则。回调不能修改 Core 或执行业务副作用。

旧 `Config.CollectContext` 获得独立可变副本；互斥的 `CollectContextReadOnly` 显式借用不可变 Context，不得修改或保留其中 slice、map、指针和 RawMessage 的可变访问。两种路径返回的 batch 都经 `copyJSON` 隔离后再验证与提交；创建、普通轮次、被动跳过及 `after_compact` 的采集条件不变。

手动 Compact 复用准备流程，可应用选中的被动 Context，但不消费驱动输入、不生成普通回答。摘要请求独立校验预算，按完整消息/工具批次选择旧历史，沿用普通请求的对话顺序，保留原生消息、多模态内容和工具调用关系；同批工具结果按调用声明顺序紧随 assistant 调用，不额外附加内部历史 ID 或执行记录清单。仅摘要请求超预算时可缩短工具文本的副本；原始历史不变。只有有效非空文本摘要可提交。

默认摘要依次覆盖目标与约束、当前状态、下一步、决策及依据、已完成工作和补充信息。已有摘要作为首条源消息参与下一次压缩；更新指令要求保留仍有效的目标与约束，合并新进展和决策，更新完成状态、阻塞与下一步，并保留准确路径、标识符和错误信息。模型只生成交接摘要，不继续执行源对话中的任务，也不能把未经确认的操作写成已完成。自定义 Compaction.SystemPrompt 可覆盖默认格式。

MaxContextBytes 默认 32 MiB、最小 4096，约束实际 Request；历史工作窗口有约两倍字节保护上限。输入优先采用有效普通生成实报 InputTokens + OutputTokens，并增量估算其后新增内容；InputTokens 已包含缓存，缓存分项不另加。Usage.Available 仅表示存在用量报告；适配器确认提供商遗漏输入或输出计数时，分别设置 InputMissing / OutputMissing（JSON 为 input_missing / output_missing，false 省略）。两个缺失标记默认 false，保持旧记录和现有调用方的语义；单项明确报告为零不表示缺失。不完整用量仍保存于消息与 Attempt 供审计，只有 Available 且两个缺失标记均为 false 的用量可充当基线。最新回复不完整时继续查找更早的完整基线，并将它之后的消息纳入尾段估算。Core 比较成功生成记录的完整 ModelSpec 和已准备请求中覆盖原回复的前缀指纹。指纹包含系统提示、消息、工具、ToolChoice、ResponseFormat 与 ProviderOptions，忽略输出上限、Reasoning、Temperature、TopP、Stop、Seed、FrequencyPenalty 和 PresencePenalty。因此单独调整解码参数可沿用实报。模型规格或输入不匹配时回退为完整内容估算；升级前生成的指纹也走同一比较，下一次成功生成会记录新的指纹。冻结 Attempt 的完整请求指纹仍包含全部参数。未报告、不完整、全零和失败用量不充当基线。估算器必须非负，并支持完整请求、空请求与不带 System/Tools/Options 的部分消息尾段。

摘要仅在普通模型与摘要模型规格相同、普通请求准备后的选中历史未转换、基线覆盖前缀指纹有效时复用真实用量。基线从选中历史内寻找，不引用保留尾段的较新回复。完整预算为真实 InputTokens + OutputTokens、基线之后所有实际选入摘要的消息估算、完整的新摘要提示词/选项/指令开销；旧请求固定开销保守保留，不做粗估减法。旁观消息即使长期没有普通生成也持续计入增量。摘要准备或工具文本缩短改变覆盖前缀时回退为完整内容估算。摘要输入、摘要输出、独立输入上限、协议和字节预算仍全部检查；摘要成功后重新检查摘要、保留历史及待加入输入的完整候选，旧基线失效，摘要 usage 不成为新窗口基线。

默认压缩条件为 Input > ContextWindow - ReserveTokens 或完整候选超预算。未设置时 ReserveTokens 取 min(floor(ContextWindow × 0.15), 32768)。近期保留目标 20000。先估算完整原生摘要请求，再取模型最大输出、显式 Compaction.OutputTokens（如有）和 ContextWindow - 摘要输入 - SafetyMargin 的最小值作为输出上限。按 ModelBudgets 可覆盖普通模型的 ReserveTokens / KeepRecentTokens。普通输出 min(期望输出或模型最大输出, ContextWindow - Input - 4096)，可用输出不足 1 时拒绝发送。SafetyMargin 只预留输出空间，不叠加到压缩阈值或独立的 MaxInputTokens 上；摘要仍独立检查完整请求与输出预算。单个工具结果明确超出字节或 Token 预算时保存有界的交付失败结果与真实 Outcome；若后选模型不可用或配置错误，保留已完成工具输出，由下一请求准备报告模型错误。聚合压力在准备阶段处理，不改写成功工具的执行事实。

摘要因 `length` 停止时，只有流和消息校验通过、无工具调用、包含非空可见正文且其余内容仅为推理的回复可用。只提取正文，记录原始 `FinishReason` 和用量，并紧接摘要插入截断提示。推理、空白或取消不能单独替换历史。完整候选通过最终检查后才提交。

若自动或手动压缩后仍超预算，并且最新保留的 Assistant 批次包含多个可并行工具，Core 只尝试一次整批省略结果正文。各结果仍按调用顺序配对，交付错误含实际执行状态和已有产物引用。首项另附公共提示，Host 可通过 `Compaction.ToolBatchOverflowNotice` 替换。仅复查通过才在同一笔提交中保存 `OmittedToolBatchID` 和实际文案。重开、重放和 Fork 按所选分支仍可见的所有标记重建。原始结果不变，不执行第二次工具或摘要调用。

每次自动压缩、手动压缩或主动交接只要保留了近期原文，就在最后一个完整消息或工具批次后投影一条 RoleUser 的 `compaction.history_end`，标明新上下文从此开始。该消息早于新到的被动上下文、环境和驱动输入。Host 可用 `Compaction.HistoryEndNotice` 替换文本。实际采用的提示随检查点保存，旧检查点没有这个字段时不补写。连续压缩不会把之前的结束标识再带入下一段保留原文。

## 主动交接与上下文提醒

`Compaction.Handoff` 默认为 nil。`&HandoffPolicy{}` 启用内置的独占工具和一次 80% 提醒。Host 可提供 `ResolveHandoff(ctx)` 动态返回当前策略，优先于静态值。新生成和 InspectContext 使用最新策略，冻结请求、重试与已发起的工具调用沿用其原始声明。启用时 Host 不能同时注册同名工具。关闭后新生成不暴露工具、交接指令和历史提醒，不移除已提交的摘要。ReadContext 保留重建已冻结请求所需的历史投影。

`handoff({summary, keep_recent})` 只允许完整的独占调用和可选推理块。参数与授权仍经工具管线校验。summary 为非空文本，keep_recent 默认为 true，按正常保留预算选取完整消息和工具批次。false 省略交接前的原文。该调用只准备本地交接，无外部工具副作用。下一次请求按摘要、边界提示、保留原文、待投递上下文、最新环境和驱动输入的顺序构建，在同一 Run 中复查并原子采用。模型看不到已采用的调用参数和准备回执。保留原文时，默认结束提示明确说明交接已完成，提醒模型从当前状态继续。无需独立摘要调用，交接不结束 Run。取消或准备失败保留原窗口，新 Run 不自动套用旧回执。

Host 可以替换 `ToolDescription` 和 `BoundaryNotice`。每个 `Reminders` 元素指定 `Threshold`（大于 0 且不超过 1）和非空 `Prompt`。nil 使用默认提醒，空数组不提醒。阈值以普通生成的压缩触发线为分母，提示可使用 `{{used_tokens}}`、`{{context_window}}`、`{{usage_percent}}`（占完整窗口的百分比）、`{{remaining_tokens}}`、`{{compaction_threshold}}` 和 `{{tokens_until_compaction}}`。

完整普通候选优先检查自动压缩。一次仅在环境之后、整组驱动输入之前追加已跨过的最高新档，作为 RoleUser 的被动 EntryContext，ContextKind 为 `handoff.reminder`。提醒本身计入最终预算。Metadata 记录已提交阈值，按分支恢复，旧提醒不进入摘要或下一周期的近期原文。用户正文中的同名标签无特殊含义。阈值提醒不启动 Run 或额外请求。

## 模型协议、重试与审计

Model 提供 Spec / Stream。Configuration.Selection 是唯一持久模型选择，ID 为解析器拥有的不透明引用；不要求等于最终 ModelSpec.ID。ModelSelection.Options 保存通用覆盖，非 nil Reasoning 覆盖 Options.Reasoning 和模型默认；nil 继承模型默认，指向空结构的指针明确使用 API 默认。ResolveModel 为新请求合并当前默认与覆盖，返回 ResolvedModel{Model, Options, Snapshot}；Options 是最终唯一请求参数。RestoreModel 根据冻结 ModelSnapshot{Spec, Data} 还原原目标，不套用当前默认或预置；返回规格必须完全匹配。Snapshot 保存最终无密钥配置，凭据值不得进入历史。固定 Config.Model 保留简单用法。Models 的直接调用允许未知窗口或最大输出保持 0；Core 的 Loop 必须具备正数 ContextWindow 和 MaxOutputTokens，固定模型在 Session 配置时校验，动态模型在新请求解析后校验。冷打开和只读历史不解析模型，因此不要求旧目标具备当前可执行预算。

SelectModel 验证通用形状并原子替换整个选择，不构造模型，不保留旧选择的覆盖。准备至冻结完成及整个 compact 期间返回 ErrBusy。冻结后允许选择下一请求的目标。Configure 仍只允许空闲时修改完整配置。ReadConfiguration 只 LoadState 并 Get 当前配置节点，不打开 Session、不扫描活动上下文，供批量查询选择使用。冷 OpenSession、ReadContext 与 Fork 不解析模型，旧模型失效不能阻止这些操作；InspectContext 才解析、准备与估算当前目标。

RequestPreparer 在预算检查前完成无副作用的目标兼容投影，只改变请求副本中的消息与宿主上下文，不改变配置。原生包装不兼容时适配器保留通用文本、工具调用及结果关系，仅省略不可回传的私有内容；原始历史与新回复的正常持久化不受影响。Core 按投影重映射来源，内容变化时丢弃旧用量基线。准备可能被多次调用；不得在 Stream 内追加实时环境或重新读取可变附件。冻结图片与稳定引用由 Host 负责。RequestValidator 单独校验完整请求，在动态输出长度确定后、候选提交前运行；部分尾段的估算不要求完整工具协议。

`RequestValidatorReadOnly` 是显式只读校验能力：同步借用完整冻结请求，不得修改或保留其中 slice、map、指针和 RawMessage 的可变访问。Core 优先调用该能力，否则仍复制后调用旧 RequestValidator；包装层必须通过 Core ValidateRequest 转发，使旧回调继续隔离，不能因为只读转发省略底层校验。无校验能力时不复制。

`RequestProjector` 是可选的只读投影边界：必须包含原准备职责且无外部副作用，输入及共享输出的嵌套数据保持不变。Core 仅在私有准备路径复用已验证消息；公开 PrepareRequest、ReadContext、InspectContext 和 CollectContext 继续保持原有隔离。旧 RequestPreparer 无需迁移。

`RequestExecutionPreparer` 在最终预算和 RequestValidator 通过后、首个 Attempt 提交前准备一次协议执行对象。输入只读，准备不执行外部动作；网络重试复用执行对象，修复请求后重新准备。返回 nil 保留原 Stream 路径，不能因此重复调用准备工厂。RequestValidator 和配置的 TokenEstimator 不因该能力被跳过；Host 包装必须保留自己的发送前职责。

`Config.EstimateTokens` 保持独立可变请求副本的边界；已保证只读的估算器可改用互斥的 `EstimateTokensReadOnly`，在多轮预算检查中借用同一份请求，不得修改或保留可变访问。Core 不识别具体 SDK 或 Host 函数，也不因此省略估算回调。

普通生成与摘要调用同一个模型入口，默认参数如下：

| 参数 | 默认 |
| --- | --- |
| MaxAttempts | 3，总数包含首次与协议修复 |
| InitialBackoff | 1 秒 |
| MaxBackoff | 5 秒；合法的较长 Retry-After 优先 |
| RequestTimeout | 每次 4 分钟 |

只有 ModelError.Transient 或请求超时触发网络重试。用户取消与明确永久错误停止；网络等待可取消。每次新 Attempt 使用独立 ID，同一逻辑请求保持 RunID / TurnID / Purpose。网络重试复用已经冻结的模型、配置、消息，不再次准备、摘要、收集环境、消费输入或运行工具。

ModelRequestRecoverer 仅处理 Provider 明确拒绝的回放数据。最多一次有效修复，占用剩余尝试预算，只改请求副本；模型身份、Options、SystemPrompt、Tools、输出预留不能改变，协议和 Token/字节预算重新校验。Models 自身只做单次请求与错误分类。Host 和 UI 不叠加模型重试。

提供商明确标记 ModelError.ContextOverflow 时，跳出原样网络重试，在完整边界最多压缩并重新生成一次。恢复期间不消费新队列输入，不重跑工具；保留完整工具批次，即使估算器低估也必须切出可压缩的旧组。再次溢出或压缩失败停止；Disabled 禁止自动溢出恢复。

ModelAttempt 独立于历史树，归属于 Session。RequestInput 固定 RolloutID、HeadID、ConfigurationID、ModelSpec、无密钥目标 Snapshot、消息下标选择和 JSON 结构差异，并保存重建结果的语义摘要。它引用历史正文，不保存每轮完整 Request。ReadContext/RebuildRequest 只加载所选祖先链上的有效窗口，不执行准备回调、环境采集、估算或模型 I/O；重建必须验证配置引用和内容摘要。

首个普通 Attempt 与选中的输入、环境、摘要采用、消费队列记录原子提交。成功回复与 Attempt 完成原子提交：正文仅保存于 EntryMessage，Outcome.EntryID 指向该节点，Outcome.Reply 为空。失败或尚未采用的摘要输出保留在 Outcome.Reply；摘要采用与 Compaction 节点原子提交并清除临时正文。审计保存失败阻止依赖动作，不把 Store 错误当作模型暂时错误。普通生成中仅完整、校验通过的 Stop / ToolCalls 回复进入对话；Generation 自带 AttemptID、ConfigurationID、冻结 ModelSpec 和覆盖上下文指纹，不依赖父 Session 的审计记录。指纹不含动态输出上限。普通生成中的失败、取消、Length 片段既不合并到成功回复，也不触发工具。

RuntimeState.CurrentAttemptID 固定尚未确认回复的普通生成。进程崩溃后显式 Continue 将无终态的旧尝试标为 interrupted，创建 RetryOf 关联的新 Attempt，通过 RestoreModel 还原同一目标并重建同一冻结输入；期间到达的输入仍留在队列。远端执行结果可能未知，不承诺外部请求恰好一次。明确取消或正常失败的 Run 会清除此指针，后续激活重新准备。已确认的助手/工具结果不重复执行。

Message.Content 是唯一有序内容来源，按原始顺序包含 Reasoning、Text、ToolCall、多模态及扩展块。message.ToolCalls() 仅派生调用列表。工具 ID 在同一消息内唯一，参数是完整 JSON。未知 Content 类型保留，由适配器明确支持或拒绝；签名、加密数据、Metadata 和大整数保持原样。

text_delta / reasoning_delta / tool_call_delta 的 content_index 必须引用最终 Content 数组中的对应类型，ToolCallID 也必须匹配。每次尝试独立校验，SDK 不从增量拼接完整回复。工具只在完整回复已确认后派发。

Request.Options 保留未指定与显式零值/false 的差别，Reasoning.Effort 使用 Provider 原生值。Core 校验结构，Models 验证协议能力。默认复用当前模型时，摘要采用 Compaction.Options，其中未指定的 Reasoning 继承当前模型解析后的推理设置，包括显式关闭、档位或预算。普通生成的 tool_choice 和 response_format 不随之继承。指定独立 Compaction.ModelID 时，通过该模型的 ResolveModel 合并其默认值与 Compaction.Options，并使用最终解析参数。SelectModel 不截断已经冻结的请求；准备与 compact 期间明确返回 ErrBusy；下一请求解析新选择。

## 工具向原会话投递输入

在工具的 `Execute` 或 `ToolFunc.Run` 内用 `session, ok := core.ToolSessionFromContext(ctx)` 取得受限句柄。调用结束后只保留句柄。后台工作使用自己的 Context、截止时间和稳定的输入 ID，勿保留本次调用的 Context 或进度回调。工具自己判断业务事件何时发生。Core 不轮询工具。

- `InjectContext` 接收 `Input.Contexts`，可以触发维护或压缩，不会启动对话。
- `Steer` 和 `FollowUp` 使用原有队列、投递边界与幂等语义。二者只入队。
- 需要唤醒时显式调用 `Continue`，成功返回 `*Run`。已有 Run 时返回 `ErrBusy`，由当前 Run 消费队列。若恰逢独立维护且有待处理输入，默认实现等待维护结束再尝试启动，等待可取消。输入已经消费完毕时可能返回 `ErrNotContinuable`。

例如，任务完成后可以用以下函数报告一次结果。调用方自行管理后台任务的生命期。

```go
func notify(ctx context.Context, session core.ToolSession, id, text string) error {
    receipt, err := session.Steer(ctx, core.Input{ID: id, Message: core.User(text)})
    if err != nil || receipt.State != core.InputPending {
        return err
    }
    _, err = session.Continue(ctx)
    if errors.Is(err, core.ErrBusy) || errors.Is(err, core.ErrNotContinuable) {
        return nil
    }
    return err
}
```

句柄可以跨越正常的 Run 结束。Session.Cancel、Run 取消完成或 Session.Close 使旧句柄失效。重开或 Fork 不会把旧句柄指向新会话。已成功入队的输入仍服从原有持久化与取消规则。

默认使用原 Session 的实现。需要统一检查权限、管理模型切换或观察 Run 的 Host 可设置 `Config.ToolSession`，按 Session ID 返回实现这四个方法的适配器，返回 nil 则不提供访问。适配器应保持队列语义，在维护期间自行安排已请求的继续执行。直接调用工具、没有注入句柄时，`ToolSessionFromContext` 返回 false。

## 工具事实、审批与控制

普通工具持久顺序是 prepared → authorized → started → completed → result。Invocation 包含稳定 ExecutionID、AssistantID、Call 和 Host 私有 Binding。TargetedTool.Bind 的结果在 Prepared 时冻结，恢复不重新绑定。Binding 不进入模型或摘要。

非串行批次先按声明顺序完成全部预检，再按 MaxParallelTools 派发。Sequential / MayEndRun 会串行化批次；Exclusive 要求调用独占该回复。结果按调用声明顺序进入下一请求，执行可以乱序完成。

已完整生成的回复若违反独占约束，或在 MayEndRun、内置 handoff 调用外带有不允许的内容，整批在绑定、审批与执行之前拒绝。每个调用按顺序收到 `invalid_tool_batch` 错误和 `OutcomeNotExecuted`，由模型在同一 Run 修正。恢复时复用已提交的结果，补齐缺失的错误。模型协议损坏等无法构造合法工具结果的情况仍按生成失败处理。

BeforeToolCall 可以通过 ToolContext.AwaitApproval 使用一个稳定审批门。请求和决定持久化；相同决定幂等，冲突决定返回 ErrAlreadyResolved。authorized 提交前 Hook 可能重入，审批门外不应产生外部副作用。AfterToolCall 返回结果补丁，可修改交付内容而不能改实际 Outcome；恢复已 completed 操作不重新运行该 Hook。

- 未 started 的准备工作可以恢复执行。
- 已 started 且没有完成事实的操作记为 OutcomeUnknown，并阻止继续，直到 Host ResolveTool。
- 已 completed 但缺结果的操作保存 result_unavailable，不为重取输出而重复执行。
- Outcome、IsError、进程退出码分别表示执行事实、交付错误与进程结果，不能互相替代。

MayEndRun 要求唯一 ToolCall，允许 Reasoning、不允许普通正文。返回 EndRun 时原子保存 ToolControl 和 Run(completed)，不生成普通 ToolResult、不调用结果处理。确认的控制不被并发 Cancel 改写。模型投影省略完整控制 Assistant，原始历史仍可查询；Fork 保留控制事实。控制工具在 Started 后中断时保存 ToolUnresolved，Host 可以明确确认普通结果或 EndRun，Core 不猜测。

## Store、历史与 Fork

[PostgreSQL 接入说明](postgres.md)介绍了共享表部署、命名空间、分支依赖和引用计数。批量读取会话目录时，可以检查 Store 是否实现可选的 `SessionMetadataReader`。它只返回已提交的事实，活动 Session 的实时状态仍取自快照。

根包 Store 提供 LoadState、Get、Scan、GetAttempt、ScanAttempts、Pending、Commit、LookupCommit、LookupInput 和 Fork。Get / Scan 按 RolloutID 读取；Attempt、状态、队列、提交与输入回执按 SessionID 读取。所有返回值是隔离副本。Attempt 分页游标按创建时的 Session Version 前进，不随结果完成改变；支持用途过滤和正反向扫描。

格式 **11** 仅支持自身；旧格式返回 ErrUnsupportedFormat，不在运行时升级、导入或改写。SQLite 在变更 WAL/Schema 前检查逻辑格式、物理 schema 与迁移账本；当前逻辑格式 11 / schema 12，离线迁移支持公开的 schema 11 基线。Memory 具有相同的原子性，但不承诺进程退出后的持久性。

可选维护接口 SessionDeleter.DeleteSession 由 Memory、SQLite 和 PostgreSQL 实现。Host 必须先停止并关闭目标 Session、阻止新的执行，再调用原子、幂等的永久删除；它清除私有 Rollout 的历史、Attempt、输入、队列与提交回执。多个 Session 共享同一 Rollout 时返回 ErrConflict，保留全部数据。Detached Fork 拥有独立副本，不受来源删除影响。删除业务元数据、索引和恢复未完成维护由 Host 负责，不调用模型或工具。

可选维护接口 `BranchDeleter.DeleteBranch(ctx, BranchDeleteRequest)` 由 Memory、SQLite 和 PostgreSQL 实现，用于共享 Rollout 的递归删枝，不改变原有 `DeleteSession` 契约。请求只选择 `SessionID` 或 `RolloutID`：按 Session 选择时，共享 Fork 仅删除该 Session 自己追加的历史及其在同一 Rollout 中的所有历史后代，保留祖先的 `Creation.ForkEntryID`；尚未追加历史的共享 Fork 仍删除其执行状态和操作记录。非共享 Session 选择整个自身 Rollout，包括它的共享 Fork。按 Rollout 选择时，`EntryID` 指定包含起点的历史子树；省略 EntryID 或选择根历史节点表示整个 Rollout。Detached Fork 的独立 Rollout 不随来源删枝删除，Fork 的来源标识只保留出处，不构成跨 Rollout 的删除依赖。

删枝原子移除受影响 Session 的状态、输入、Pending、Attempt、提交回执及分支操作记录；删除范围之前的祖先历史即使由被删 Session 写入，也保留给存活分支。返回 `BranchDeleteResult`，包含 RolloutID 和排序后的实际删除 SessionIDs。Host 必须在调用前停止、关闭所有受影响 Session 并阻止新的执行，负责保存业务删除意图、处理自己的关系和外部索引；Core 不解释 Host 的任务、权限或父子关系。不存在的目标幂等成功，不重复使用已删除身份；重试的 SessionIDs 可以为空，Host 不依赖该列表恢复第一次调用的结果。

存活 Session、历史 Projection、工具状态、Pending、输入回执和全部 Attempt 的固定模型输入等持久引用都会受保护，不只检查当前 Head。若存活数据仍需要拟删节点，返回 ErrConflict 且不改变任何数据。独有 payload 随 owner 引用删除回收，其他分支和 Rollout 的引用继续保留正文。SQLite 在单次立即事务中选择、核对和删除；Memory 在单次写锁中完成。并发 Fork 在最终发布时重新核对来源 Session 和历史边界，不能从已删除的缓存节点重新创建分支。逻辑格式 11 与 schema 12 不变；数据库文件的物理缩小仍由 Reclaim 负责。

Commit 包含稳定 ID、ExpectedVersion、Entries 和 Attempts 变更。Store 在一次原子操作中检查 CAS、分配 Rollout Sequence、执行同一个 Reduce 与 ApplyAttemptMutation、保存记录、Projection、RuntimeState、Attempt、Pending、Input 索引及回执。只有 Attempt 变更的提交仍推进 Session Version，Receipt 的 FirstSequence/LastSequence 均为零，不占用 Rollout Sequence。Entry.Version 是写入 Session 的本地版本；Entry.Sequence 是 Rollout 顺序，两者独立。创建 Attempt 时必须验证固定 Head 的协议完整性、Configuration 引用与归属；成功结果只能关联同一提交中新写入的合法节点。

确认前 Session 不推进缓存。错误后最多用独立 5 秒 Context 查询 LookupCommit，验证 ID、Digest、Version 和 CurrentVersion；其他所有者已推进版本时仍停止。相同 Commit ID 相同内容幂等，不同内容冲突。Reload 只供 Host 重新建立独占所有权后的空闲句柄使用。

SQLite 使用纯 Go 驱动、WAL、synchronous=FULL、busy_timeout=5000。写入使用 BEGIN IMMEDIATE；分页读取通过独立的只读连接池使用同一 deferred 事务快照。输入正文按索引读取，RuntimeState 只保留当前批次、审批、待办数量、分支引用和最近 Run。普通提交不扫描历史。Session 缓存有效窗口与必要引用，不持有完整历史树。Stats.RowsRead 统计逻辑记录读取，不包含正文表批量查询，也不等于数据库内部扫描量。

Fork 边界包含所选历史节点且必须协议完整。Shared 共享不可变祖先，Detached 分页复制所选路径并在完成后发布。稳定子 Session ID 与 ForkRequest 摘要用于重试确认；重试返回新句柄，Host 负责唯一活动实例。子会话继承所选位置的历史配置、Selection 与完整结果，不采用父会话的当前选择，不继承 Parent 的 Attempt、队列、运行中授权或审批。复制的 Generation 仅为来源与用量元数据，不要求父 Attempt 存在。关闭 Parent 不关闭 Child，Fork 不回滚文件或复制活动进程。清理规则见 Store 的引用与 Rollout 状态 API。

## 事件与断线恢复

Subscribe 非阻塞、尽力投递，溢出关闭并返回 ErrSlowSubscriber。先订阅，再获取 Snapshot 和分页历史；按 Entry ID 去重。Event.Sequence 与 Snapshot.EventSequence 只属于当前 Session 句柄，Host 用运行实例 Epoch 区分重启，不把事件序号当持久历史游标。

AttemptStatus 提供 Purpose、Run/Turn/Attempt ID、Attempt、MaxAttempts、State、NextRetryAt 和安全错误代码。Snapshot 原子读取当前 RuntimeState、运行/维护/停止状态与尝试信息。重连恢复当前状态并忽略快照序号之前的增量；失败 Attempt 的临时输出不能恢复为对话事实。浏览器重连不调用 Prompt 或 Continue，也不取消服务器工作。

### SQLite 大字段归属

`inputs`、`pending` 保存实际事件引用，输入编辑后更新到新的不可变队列事件。接收 Digest 继续表示原输入幂等身份，不能用于定位编辑后的正文。

SQLite 私有 envelope 将声明字段中至少 4096 字节的内容放入 `payloads`，以 SHA-256 共享不可变字节；短值内联。字符串按 UTF-8 存储，不透明 JSON 按持久化边界上的 JSON 字节存储。字段语法覆盖 Message/Content、工具参数与结果、配置、审批、Compact、RequestInput Snapshot/Changes，以及 State/Projection/Attempt 中的对应位置。内容来源和媒体类型不参与判断；不递归拆解供应商 JSON，不重新编码图片。

`payload_refs` 将字节关联到 Entry（含 Projection）、Session State 或 Attempt 的完整主键。替换引用、追加历史、更新状态、写回执和回收失去全部引用的候选正文在同一事务中完成。删除使用数据库候选集合，不把全部历史 hash 载入内存。Detached Fork 登记自己的引用，删除来源不会破坏子分支；未发布 Fork 的分批清理也释放引用。

分页先按还原后的逻辑大小选记录，再批量校验、加载所需正文；缺失、长度或 hash 不符返回错误。单条超预算记录仍由现有专用读取路径处理，不承诺与单条大小无关的固定内存。Store 返回完整逻辑对象，内部 hash 不进入 Core 消息、模型协议或 Host 工具。Memory 和其他 Store 不需要复制这个物理布局。
