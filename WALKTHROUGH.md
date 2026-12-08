# 以“自有大模型程序用户”视角完整走通 `hb-host`（实操手册）

## 0. 你现在的角色与手头材料

假设你是芯片设计团队的一名工程师，**不使用** `hb-host` 内置的 `dsh` / `claude-code` / `codex` 做题，而是自己用 Python 写了一个轻量大模型命令行工具 **`signoff-bot`**，想用 `hb-host` 把它在“芯片签核报表审计”场景上的准确率自动拉满：

- **`signoff-bot-runtime/`**（你的自有程序，由 Opus 5.5 生成）：
  纯 Python 3.12 标准库编写的 CLI（`bin/signoff-bot`），支持调 Anthropic `/v1/messages`。初版 `v0` 只扫工作目录顶层文件、单轮直出 `<write_file>`，不做子目录扫描、不做 Python 单位换算、也不做输出 JSON 自检；但它预留了 `--config-dir` 扩展口（`system_prompt.txt`、`config.json`、`plugin.py` 的 `build_context` / `get_tools` / `post_check` 钩子）。
- **`signoff-bot-adapter/`**（对照 `docs/add-a-product.md` 写的薄适配层）：
  包含 `product.json`、`launch.py` 与初始 `harness/`（`start`、`MANIFEST.md`、`config.json`、`system_prompt.txt`）。
- **`cases/`**（你的 5 个业务签核 Case + 5 份格式合法但算错的 `--wrong` 反例，由 Neon 生成）：
  - **练习侧（3 题，开发 Agent 可见题面与输入，不可见判分与参考解）**：
    `timing-slack-audit`（多工艺角 `ns`/`ps` 时序裕量）、`power-rail-budget`（子模块 `uW`/`mW` 温度折算功耗）、`drc-waiver-triage`（DRC 豁免过期与未豁免分类）。
  - **考试侧（2 题，开发 Agent 全程盲测）**：
    `ir-drop-hotspot-exam`（多电源域 `V`/`mV` 压降热点）、`clock-skew-matrix-exam`（多模式 `ns`/`ps` 时钟偏斜矩阵）。

---

## 1. 在服务器通过 Git 拉取最新 `hb-host` 与试用套件

在评测服务器终端依次执行（每条均 `< 350` 字节、不打印任何密钥；试用材料已推送到独立孤儿分支 `demo/signoff-dogfood`，不污染 `feat/hb-product` 主开发分支）：

**1.1 更新 `hb-host` 到最新提交（`c37e277`），并用 `git clone` 拉取 `demo/signoff-dogfood` 试用材料：**
```sh
W=/localdata/$(id -un)/colleague-smoke; cd ~/autoalw/hb-product && git pull --ff-only && git log -1 --oneline && rm -rf "$W/dogfood" && git clone --depth 1 -b demo/signoff-dogfood https://github.com/Xi0ng-Jun/harness-builder.git "$W/dogfood" && hb() { PYTHONPATH="$HOME/autoalw/hb-product/src" PYTHONDONTWRITEBYTECODE=1 python3 -B -m harness_builder "$@"; }
```

**1.2 按 `docs/add-a-product.md` 为站点配置注册新产品 `signoff-bot`（复制一份独立 `site-dogfood.toml`，不改原有站点文件）：**
```sh
W=/localdata/$(id -un)/colleague-smoke; cp "$W/demo/site.toml" "$W/dogfood/site.toml" && printf '\n[products.signoff-bot]\npath = "%s/dogfood/signoff-bot-runtime"\nadapter = "%s/dogfood/signoff-bot-adapter"\n' "$W" "$W" >> "$W/dogfood/site.toml" && export HB_SITE="$W/dogfood/site.toml"
```

---

## 2. 建项目、体验 `tasks new` 防呆与 `--wrong` 错解重放

**2.1 新建项目，并亲手体验一次 `hb-host tasks new` 制题脚手架（空题面会被 `tasks check` 立即拦截）：**
```sh
W=/localdata/$(id -un)/colleague-smoke; cd "$W/dogfood" && hb new signoff-proj && cd signoff-proj && hb tasks new scratch-case && hb tasks check || true
```

**2.2 换上正式的 5 道业务题与反例，填入 `project.toml`（做题用 `signoff-bot`，开发 Agent 默认 `claude-code`，也可随时改成 `dsh`）：**
```sh
W=/localdata/$(id -un)/colleague-smoke; M=ExternalAPI-Physical-Design-deepseek-v4-1-flash-volcengine-public; cd "$W/dogfood/signoff-proj" && rm -rf tasks && cp -r ../cases/tasks ./tasks && cp -r ../cases/samples ./samples && cp ../cases/project.toml.template ./project.toml && sed -i "s|<MODEL>|$M|g" project.toml
```

**2.3 依次执行 `doctor --model`（真请求探针）、静态查题、`setup`、以及带 `--wrong` 的单题五步动态验题：**
```sh
W=/localdata/$(id -un)/colleague-smoke; cd "$W/dogfood/signoff-proj" && hb doctor --model && hb tasks check && hb setup && hb tasks check --run timing-slack-audit --wrong samples/timing-slack-audit-wrong
```
> 预期看到：`doctor --model` 全 `ok`；`5 tasks, 0 with problems`；以及 `ok  practice  timing-slack-audit  reference 1  nop 0  replay 1  wrong 0  product ok`。

---

## 3. 一条命令无人值守优化、看中文对比表与导出成品外挂

**3.1 用全新 `hb-host go --exam --detach` 后台一条龙跑完全流程（`check → baseline → develop → deliver → exam → report`）：**
```sh
W=/localdata/$(id -un)/colleague-smoke; cd "$W/dogfood/signoff-proj" && hb go --exam --detach && sleep 2 && hb status
```

**3.2 运行期间随时查看实时状态与无人值守日志（看到 `in use: no` 即表示全流程结束）：**
```sh
W=/localdata/$(id -un)/colleague-smoke; cd "$W/dogfood/signoff-proj" && hb status && tail -n 20 state/go.log
```

**3.3 结束后查看中文对比总表、生成可视化 HTML，并用 `export` 导出可直接拿回生产使用的外挂：**
```sh
W=/localdata/$(id -un)/colleague-smoke; cd "$W/dogfood/signoff-proj" && head -n 45 state/report/report.md && hb view --out signoff-view.html && hb export ./exported-signoff-harness && ls -la ./exported-signoff-harness
```
