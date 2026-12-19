# Roadmap

## Next
- zerolog support
- `logr` calls (`logger.Info(msg, kv...)`), as used by Kubernetes controllers
- Compare struct fields (with `json` tags) against dotted keys elsewhere, so a struct under `"user"` and `"user.id"` as a string are found
- Follow loggers stored in struct fields when every assignment to the field adds the same group
- Read `_test.go` files on request

## Later
- Check several modules in one run, for services that share an index
- Read a `ReplaceAttr` or zap encoder config to learn renamed keys and time encoders
- Test on Windows and macOS, and against a running OpenSearch
