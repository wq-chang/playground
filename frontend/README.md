# Frontend

React 19 + TypeScript + Vite frontend for the playground monorepo, using Mantine and TanStack Router.

## Commands

```bash
npm install
npm run dev       # Development server at http://localhost:5173
npm run build     # tsc -b + Vite production build
npm run test      # Vitest
npm run lint      # Oxlint (type-aware via tsrs)
npm run format    # Oxfmt (sorts imports and package.json fields)
```

## Tooling

- **Linting:** [Oxlint](https://oxc.rs/docs/guide/usage/linter) configured in `.oxlintrc.json`, with type-aware rules enabled through `tsrs`. On NixOS, `programs.nix-ld.enable = true` is required for the type-aware backend binary.
- **Formatting:** [Oxfmt](https://oxc.rs/docs/guide/usage/formatter) configured in `.oxfmtrc.json`, with built-in import sorting and `package.json` field sorting enabled. Use `npx oxfmt --check .` to check formatting without writing.
- **Testing:** Vitest with jsdom.
