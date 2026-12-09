src: web/assets/app.css
color: --color-bg, --color-surface, --color-surface-2, --color-text, --color-text-muted, --color-border, --color-border-strong, --color-primary, --color-primary-text, --color-primary-soft, --color-danger, --color-danger-soft, --color-ok, --color-ok-soft, --color-warn, --color-warn-soft
space: --space-4, --space-8, --space-12, --space-16, --space-24, --space-32, --space-48
radius: --radius-4, --radius-6, --radius-8（999 仅状态胶囊）
primitive: --prim-* 12 色（bg/surface/surface-2/text/muted/border/border-strong/primary/primary-text/primary-soft/danger/danger-soft/ok/ok-soft/warn/warn-soft）
font: --font-12, --font-13, --font-15, --font-18, --font-24
z: --z-base, --z-sticky, --z-modal

2026-12-10 0.24.0 icons：`assets/icons.svg` 收录 53 个 Feather 符号（MIT），统一 `fill="none" stroke="currentColor" stroke-width="2"` 落在 symbol 属性上；页面只用 `.ic`（1em/15px）控制尺寸与 `fill:none; stroke:currentColor` 兜底，不新增颜色 token。新增类：`.kv-grid`（430px 自适应两列）、`.topo/.node/.nk/.nv/.arrow`、`.wform/.wfield`、`.colrow/.dsn-head/.dsn-row/.chk`、`.steps`。
