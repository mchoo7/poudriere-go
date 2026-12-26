# Bundled C dependencies

Both imports come from FreeBSD Poudriere at commit
`e4cdc89b7d8a25b0c82cd51a760dcd7116387885`. The build uses the sources
in this directory. No separate checkout or system libucl package is required.

| Dependency | Use | License |
| --- | --- | --- |
| [libucl](libucl/) | The [cgo adapter](../internal/ucl/) links the parser into Poudriere for daemon configuration, queue messages and package manifests. | [COPYING](libucl/COPYING) |
| [cpdup](cpdup/) | The [build script](../scripts/build-cpdup.sh) compiles a separate program for jail and source tree copies. | [LICENSE](cpdup/LICENSE) |

Poudriere looks for `cpdup` in `libexec/poudriere` under the installation
prefix, then in system directories and finally in the caller's `PATH`.
Only absolute directories are searched.

The Go module [go-sqlite3](https://github.com/mattn/go-sqlite3) supplies
the SQLite amalgamation through cgo. Its version and checksum are in
`go.mod` and `go.sum`. This keeps the build independent of FreeBSD private
libraries. Refresh the [driver license](go-sqlite3.LICENSE) when updating
the module.

## Updating the imports

Keep local integration changes in the adapter and build script. When
updating libucl, check the source links in `internal/ucl/` and the adapter's
use of `ucl_internal.h`. Record the new upstream revision here.

Run `make GOFLAGS=-a` after changing vendored headers so cgo recompiles
the library. FreeBSD builds link cpdup statically, so rebuild it after
base library updates. Run the [installation and compatibility checks](../docs/testing.md)
before distributing the new build.
