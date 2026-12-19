# AI Agent Guide for Playground Monorepo

This document helps AI assistants understand the repository structure, conventions, and patterns. For language-specific guidance, see `services/<language>/AGENTS.md`.

**Repository type:** Polyglot monorepo for tech exploration (learning, not production)
**Primary tech stack:** Go, Java, TypeScript/React, Kafka, PostgreSQL, Keycloak

---

## Quick Start

Key constraint: **This is a tech exploration project**, not production. The goal is learning new technologies and patterns.

Tech stack by service:

- **Go services** (`services/go/`) - net/http, Kafka consumer, PostgreSQL, manual queries
- **Java services** (`services/java/`) - Keycloak SPI (Java 21) + future reporting service (Java 25)
- **React frontend** (`frontend/`) - React 19, TypeScript, TanStack Router, Keycloak auth
- **Event stream** - Kafka for Keycloak user events → Go backend consumer
- **Local dev** (`localmock/`) - Docker Compose for all services

---

## Repository Layout

```
playground/
├── .moon/                      # Moon workspace config and shared tasks
├── services/
│   ├── go/                    # Go services (shared go.mod)
│   │   ├── go.mod           # Single module for all services
│   │   └── */                # Individual services with main.go
│   └── java/                 # Java Maven multi-module
│       ├── pom.xml          # Parent (Java 25 default)
│       ├── keycloak-custom/  # Keycloak SPI parent (Java 21 override)
│       │   └── keycloak-user-event-listener/  # Custom listener
│       └── [future] reporting-service/  # Sibling module (Java 25)
├── frontend/                  # React 19 + TypeScript + Vite
│   ├── src/
│   │   ├── routes/          # TanStack Router definitions
│   │   ├── pages/           # Page components
│   │   ├── layouts/         # Layout components
│   │   └── services/        # Client-side utilities
│   └── dist/                # Built output
├── docs/                      # Central documentation (single source of truth)
│   ├── ARCHITECTURE.md       # System design, tech choices, exploration goals
│   ├── SERVICES.md          # Service catalog, ports, build commands, integration
│   └── DEVELOPMENT.md       # Local setup, troubleshooting, testing
├── localmock/                 # Docker Compose environment + secrets
├── scripts/                   # Repo-level Moon project + helper scripts
├── README.md                  # Project overview
└── AGENTS.md                  # This file
```

---

## Key Conventions

### **Documentation Authority**

Detailed information lives in `docs/` (single source of truth). `AGENTS.md` guides AI decisions; `docs/*` contains implementation details. Update docs in the same commit as code changes.

### **Java: Multi-Module Maven**

- Parent POM at `services/java/pom.xml` defaults to Java 25
- `keycloak-custom/pom.xml` overrides to Java 21 for Keycloak compatibility
- Children inherit via parent reference; override only what's needed

### **Docker Build Context**

Maven builds require context at parent directory: `context: ../services/java/` (not at child module level). This allows the Dockerfile to access the full POM hierarchy.

### **Environment Variables**

Use `direnv exec <dir>` in shell commands or Moon tasks to load `.envrc` before running local-environment commands.

Example:

```bash
moon run :local-up
```

### **React Component Organization**

Route files export only the Route definition; components live in separate files. This satisfies oxlint's fast-refresh rule (`react/only-export-components`).

✅ **Correct:**

```typescript
// routes/about.tsx - only route definition
export const Route = {
  path: '/about',
  component: About
};

// pages/About.tsx - component lives here
export function About() {
  return <h1>About</h1>;
}
```

---

## Useful Commands

See `moon run :help` for the local task shortcuts. Common commands:

```bash
# Install + build
moon run :build                          # Build all services
moon run :build-go                       # Go only
moon run :build-java                     # Java/Maven only
moon run :build-web                      # Frontend/Vite
moon run :build-docker-compose           # Build local Docker images

# Test
moon run :test                           # Run all tests (passWithNoTests flag for empty suites)
moon run :test-go                        # Go only
moon run :test-java                      # Java only
moon run :test-web                       # Frontend only

# Lint
moon run :lint                           # All services

# Local development
moon run :local-up                       # Start all services (uses direnv)
moon run :local-down                     # Stop all services
moon run :local-bootstrap                # Start and bootstrap localmock
```

**Docker commands** (from `localmock/`):

```bash
docker compose build    # Build all images
docker compose up -d    # Start services
docker compose logs -f  # Follow logs
```

---

## Integration Points

See `docs/ARCHITECTURE.md` for system design and `docs/SERVICES.md` for ports/services.

Quick reference:

- **Keycloak → Kafka → Go Backend:** User events flow from Keycloak (published via custom SPI listener) → Kafka topic → Go service consumes and updates PostgreSQL
- **Frontend Auth:** Keycloak integration via `@keycloak/keycloak-js`; token refresh in `frontend/src/services/authService.ts`
- **Databases:** Keycloak has own PostgreSQL; backend has separate PostgreSQL (both in `docker compose`)
- **Common ports:** Frontend 5173, Keycloak 8080, Kafka 9092, PostgreSQL 5432/5433

---

## Common Patterns and Decision Trees

**When to add a Go service:** Lightweight microservice for event processing, API endpoint with minimal dependencies. Use `net/http` (no framework); add to `services/go/` with own `main.go`.

**When to add a Java service:** Keycloak SPI extension → add to `keycloak-custom/` parent with Java 21. New reporting/analytics service → add sibling module at `services/java/` with Java 25. Use Maven; inherit from parent POM.

---

## Known Limitations and Workarounds

| Issue                         | Cause                                                                 | Solution                                                                                                  |
| ----------------------------- | --------------------------------------------------------------------- | --------------------------------------------------------------------------------------------------------- |
| **Java version conflict**     | Keycloak requires Java 21; future services may need Java 25+          | Maven multi-module allows per-module overrides; `keycloak-custom/pom.xml` overrides `<source>21</source>` |
| **direnv not loaded**         | Local environment commands need secrets from `localmock/.envrc`       | Use the `:local-*` Moon tasks or wrap commands with `direnv exec localmock`                               |
| **Oxlint fast-refresh fails** | Route files exporting both Route config and components                | Separate components to `frontend/src/pages/`; route files only export Route                               |
| **Oxlint type-aware lint fails on NixOS** | `tsrs` is a dynamically linked FHS binary                  | Enable `programs.nix-ld.enable = true` in NixOS config                                                    |
| **Docker build fails**        | Maven can't find parent POM if build context is at child module level | Build context must be at parent directory (`../services/java/`)                                           |

**Troubleshooting common issues:**

- Docker: "Could not find parent pom.xml" → check `docker-compose.yml` build context is `../services/java/`, not nested
- Local secrets missing → Use `moon run :local-up` or `direnv exec localmock <command>`
- Frontend tests timeout → Current test count is 0; `npm test` uses `--passWithNoTests` flag to complete

---

## CI & Automation

### Moon-Based Change Detection

The CI pipeline uses moon's project graph and Git-based affected detection (no standalone script):

- **Detection:** `MOON_BASE=<base-sha> MOON_HEAD=<head-sha> moon query projects --affected --downstream deep`
- **Ref resolution:** PRs compare `pull_request.base.sha` → `head.sha`; pushes use `github.event.before` → `github.sha`; a zero base SHA falls back to `origin/main`
- **Language flags:** per-language queries with `--language <go|java|typescript> --tasks '...'` emit `has_{go,java,web}_projects` and `has_{go,java,web}_docker_projects`
- **Dependency propagation:** `dependsOn` in `moon.yml` plus `--downstream deep` rebuilds dependent projects (e.g. `go-services`/`go-library` changes affect Go services)
- **Dockerfile changes:** `.moon/tasks/docker.yml` inherits `docker`/`docker-push` into application projects containing a `Dockerfile`; since the Dockerfile is a project input, Dockerfile-only edits mark that project affected

See `docs/CI.md` for detailed architecture.

### GitHub Actions Workflows

- **`.github/workflows/ci.yml`:** `detect-changes` computes the flags, then `go-ci` / `java-ci` / `web-ci` run only when their project or Docker flag is true; each job runs `moon run :<task> --affected`, builds affected images via `:docker` on PRs, and builds plus pushes them to GHCR via `:docker-push` on `main`
- **`.github/workflows/cd.yml`:** runs after a successful CI run on `main`, re-detects deployable projects via `moon query projects --affected --tasks 'docker|docker-push'`, and lists them (deploy logic is still a TODO)
- **Dependabot:** `.github/dependabot.yml` updates `github-actions`, `gomod`, `npm`, `maven`, and `docker` ecosystems (one `docker` entry per Dockerfile directory)

---

## Maintenance

- **Last verified:** 2026-04-23
- **Version compatibility:** Go 1.27, Java 21/25, Node v26, PostgreSQL, Kafka, Python 3.12
- **Discipline:** Code changes must update docs in same commit to prevent drift

**Verify against codebase:** Run `moon run :build`, `moon run :test`, and `moon run :lint` to catch issues; check `docs/SERVICES.md` ports against `docker-compose.yml`; verify Java versions in POMs match constraints; verify CI affected detection locally with `MOON_BASE=main MOON_HEAD=HEAD moon query projects --affected --downstream deep`.
