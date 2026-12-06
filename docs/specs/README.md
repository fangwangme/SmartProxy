# Specs
Use this directory for product specs, technical specs, requirements, and acceptance criteria that should be shared through Git.

## Naming
Name specs by module, feature area, or long-lived product surface. Do not prefix spec files with dates: `module-or-feature-name.md`

## Workflow
For feature work, update or create the relevant spec before implementation planning. Keep dated decisions, implementation details, research, and review notes in `.agents/plans/` or `.agents/notes/`.

## Contents
- [proxy-quality-scoring.md](proxy-quality-scoring.md): the feedback protocol, scoring model, candidate pool, outage guard and persistence, with their rationale. The current design.
- [service-runtime.md](service-runtime.md): the Go service around it - HTTP surface and access control, handout and feedback wire contract, concurrency, scheduler, shutdown, PostgreSQL, time zones, logging, CLI, test environment, and compatibility with v3.3.8.
- [WhitePaper.md](WhitePaper.md): the V3.0 design note. Historical, not maintained.
