# Velox repository guide

## Development

- Go implementation and tests live in `go/`. The root `index.go` exposes the public entry points. Run `go test ./...` from the root. GitHub CI runs the Go suite with `-race`.
- JavaScript implementation lives in `js/client/` and `js/server/`. Run `bun install --frozen-lockfile` and `npm test`. Rebuild `js/build/bundle.js` with `npm run build` after changing browser client code. The Go package embeds that bundle.
- The [README](README.md#vmap-and-vslice) documents the current container API. The [original VMap and VSlice design](docs/VMAPSLICE.md) lives in `docs/`.

## Releases

A stable GitHub release with a `vMAJOR.MINOR.PATCH` tag triggers [npm publishing](.github/workflows/publish.yml). The workflow derives the `veloxjs` version from the tag, builds and tests the package, then publishes it via npm Trusted Publishing. A tag push alone runs CI.

## Task tracking

this project uses meads for task tracking. to read or write project tasks, run `md prime`
