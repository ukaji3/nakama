# Vendored xterm.js

The browser shell of the control panel (Issue #167, ADR 0032) draws the
terminal with xterm.js. These files are copied verbatim from the npm
tarballs listed below by `scripts/vendor-xterm.sh`, after checking each
tarball's sha512 integrity against the npm registry. Do not edit them;
change the versions in the script and run it again. Source maps are not
copied (the `sourceMappingURL` comments therefore name missing files,
which only matters with the browser's developer tools open).

All packages are under the MIT License (see the LICENSE-* files and
THIRD-PARTY-NOTICES).

| Package | Version | Files | Integrity |
| --- | --- | --- | --- |
| `@xterm/xterm` | 6.0.0 | `xterm.mjs` `xterm.css` | `sha512-TQwDdQGtwwDt+2cgKDLn0IRaSxYu1tSUjgKarSDkUM0ZNiSRXFpjxEsvc/Zgc5kq5omJ+V0a8/kIM2WD3sMOYg==` |
| `@xterm/addon-fit` | 0.11.0 | `addon-fit.mjs` | `sha512-jYcgT6xtVYhnhgxh3QgYDnnNMYTcf8ElbxxFzX0IZo+vabQqSPAjC3c1wJrKB5E19VwQei89QCiZZP86DCPF7g==` |
| `@xterm/addon-unicode11` | 0.9.0 | `addon-unicode11.mjs` | `sha512-FxDnYcyuXhNl+XSqGZL/t0U9eiNb/q3EWT5rYkQT/zuig8Gz/VagnQANKHdDWFM2lTMk9ly0EFQxxxtZUoRetw==` |
| `@xterm/addon-web-links` | 0.12.0 | `addon-web-links.mjs` | `sha512-4Smom3RPyVp7ZMYOYDoC/9eGJJJqYhnPLGGqJ6wOBfB8VxPViJNSKdgRYb8NpaM6YSelEKbA2SStD7lGyqaobw==` |
