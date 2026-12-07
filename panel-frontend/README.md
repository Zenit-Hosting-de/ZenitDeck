# ZenitDeck panel frontend

Angular (22, standalone, signals, zoneless) with zenit-ui. The panel serves the build from the
same origin as its Connect-RPC API; the Makefile copies `dist/panel-frontend/browser` into
`panel/internal/web/dist`.

## Setup

```bash
npm ci
```

zenit-ui is installed as `zenit-ui@npm:@zenit-hosting/zenit-ui` (never the unscoped `zenit-ui`)
and was wired with `ng generate zenit-ui:ng-add --themes`.

## Commands

| Command | What it does |
| --- | --- |
| `npm start` | `ng serve` on :4200; `proxy.conf.json` forwards `/zenitdeck.*`, `/install.sh`, `/releases` and the terminal WebSocket `/ws` to the panel on `http://localhost:8080` (the panel checks the `Origin` of `/ws/terminal`, so set its `public_url` to `http://localhost:4200` for this setup) |
| `npm run build` | production build into `dist/panel-frontend` |
| `npm test` | unit tests (Vitest, jsdom, headless) |
| `npm run lint` | angular-eslint plus a check that `public/theme-init.js` is current |
| `npm run e2e` | Playwright against `ng serve` with mocked API routes (chromium from `PLAYWRIGHT_BROWSERS_PATH`) |
| `npm run gen` | regenerates `src/gen` from `../proto` with protoc-gen-es v2 (needs `buf` on `PATH`) |
| `npm run theme-init` | regenerates `public/theme-init.js` from `zenitThemeInitScript()` |

## Layout

- `src/app/core`: Connect transport (`createConnectTransport`, `credentials: 'same-origin'`,
  redirect to login on `Unauthenticated`), API services (`AuthApi`, `ServerApi`), session, guards,
  formatting, settings (`core/settings/app-settings.json`).
- `src/app/i18n/texte.ts`: every German UI text in one place.
- `src/app/pages`: login (password, then TOTP), server list, server detail, "coming later" pages.
- `src/app/features`: one folder per feature with its API wrapper, error mapping, settings
  (`*-settings.json` behind an injection token), components and `*.routes.ts`:
  `server-services` (units and journal), `updates` (updates, job progress, fleet overview),
  `clusters` (logical clusters, drift, maintenance mode, cluster filter), `rollouts`,
  `alerts` (alerts, rules, channels, header badge) and `terminal` (web terminal, session
  audit and replay). Their texts live in `i18n/texte.ts` like all others.
- `src/app/shared`: label editor, form helpers, the fresh-second-factor flow (`step-up`) and the
  tab bar of the server pages (`server-nav`), built from zenit-ui building blocks.
- `src/app/placeholders`: stand-ins for components zenit-ui does not have yet, see
  `docs/zenit-ui-requests.md` in the repository root.

## CSP and the theme init script

zenit-ui's `ng-add` puts the theme init script inline into `<head>`. The panel sends
`script-src 'self'`, so the same script is served as `public/theme-init.js` and loaded with
`<script src>`. After changing the `provideZenitTheme()` config, update `scripts/theme-init.mjs`
and run `npm run theme-init`.
