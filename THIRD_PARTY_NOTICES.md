# Third-Party Notices — Hanzo Cloud (OSS Core)

This file lists all compiled Go module dependencies in `hanzo.ai/cloud` (`./cmd/cloud/...`),
along with their pinned versions, licenses, and copyright/attribution notices extracted
directly from each module's upstream `LICENSE` / `NOTICE` files.

For verbatim Apache-2.0 Section 4(d) attribution notices and separately-licensed module disclosures,
see [`NOTICE`](./NOTICE).

- **Total compiled dependency modules:** 276
- **Primary module:** `hanzo.ai/cloud` (`Apache-2.0 OR MIT`)
- **Separately-licensed non-permissive modules:** 8 (6 Lux Ecosystem License v1.2, 1 LGPL-3.0/GPL-3.0/BSD-3-Clause, 1 MPL-2.0)
- **AGPLv3 / SigNoz Enterprise (`ee/`) modules:** 0

## License Summary

| License | Module Count |
|---|---:|
| MIT | 89 |
| Apache-2.0 | 66 |
| BSD-3-Clause | 64 |
| Apache-2.0 OR MIT | 17 |
| Apache-2.0 / BSD-3-Clause | 10 |
| ISC | 10 |
| Lux Ecosystem License v1.2 | 6 |
| BSD-2-Clause | 4 |
| Apache-2.0 / MIT | 2 |
| Apache-2.0 OR MIT (Hanzo AI) | 1 |
| BSD-3-Clause (parent module luxfi/math) | 1 |
| BSD-3-Clause / Apache-2.0 OR MIT | 1 |
| CC0-1.0 | 1 |
| LGPL-3.0 (library) / GPL-3.0 (CLI) / BSD-3-Clause (Lux) | 1 |
| MIT / BSD-3-Clause | 1 |
| MPL-2.0 | 1 |
| Unlicense | 1 |

## Compiled Modules (`./cmd/cloud/...`)

| Module | Version | License | Copyright / Attribution |
|---|---|---|---|
| `filippo.io/edwards25519` | `v1.2.0` | BSD-3-Clause | Copyright (c) 2009 The Go Authors. All rights reserved. |
| `filippo.io/hpke` | `v0.4.0` | BSD-3-Clause | Copyright 2009 The Go Authors. |
| `github.com/alexedwards/argon2id` | `v1.0.0` | MIT | Copyright (c) 2018 Alex Edwards |
| `github.com/ALTree/bigfloat` | `v0.2.0` | MIT | Copyright (c) 2015 Alberto Donizetti |
| `github.com/andybalholm/brotli` | `v1.2.2` | MIT | Copyright (c) 2009, 2010, 2013-2016 by the Brotli Authors. |
| `github.com/asaskevich/govalidator` | `v0.0.0-20230301143203-a9d515a09cc2` | MIT | Copyright (c) 2014-2020 Alex Saskevich |
| `github.com/aymerick/douceur` | `v0.2.0` | MIT | Copyright (c) 2015 Aymerick JEHANNE |
| `github.com/aymerick/raymond` | `v2.0.2+incompatible` | MIT | Copyright (c) 2015 Aymerick JEHANNE |
| `github.com/beorn7/perks` | `v1.0.1` | MIT | Copyright (C) 2013 Blake Mizerany |
| `github.com/bits-and-blooms/bitset` | `v1.24.4` | BSD-3-Clause | Copyright (c) 2014 Will Fitzgerald. All rights reserved. |
| `github.com/boombuler/barcode` | `v1.0.1` | MIT | Copyright (c) 2014 Florian Sundermann |
| `github.com/bradleyfalzon/ghinstallation/v2` | `v2.18.0` | Apache-2.0 | Copyright 2019 ghinstallation AUTHORS |
| `github.com/btcsuite/btcd` | `v0.25.0` | ISC | Copyright (c) 2013-2025 The btcsuite developers; Copyright (c) 2015-2016 The Decred developers |
| `github.com/btcsuite/btcd/btcec/v2` | `v2.5.0` | ISC | Copyright (c) 2013-2025 The btcsuite developers; Copyright (c) 2015-2016 The Decred developers |
| `github.com/btcsuite/btcd/btcutil` | `v1.1.6` | ISC | Copyright (c) 2013-2017 The btcsuite developers; Copyright (c) 2016-2017 The Lightning Network Developers |
| `github.com/btcsuite/btcd/chaincfg/chainhash` | `v1.1.0` | ISC | Copyright (c) 2013-2023 The btcsuite developers; Copyright (c) 2015-2016 The Decred developers |
| `github.com/btcsuite/btcd/chainhash/v2` | `v2.0.0` | ISC | Copyright (c) 2013-2025 The btcsuite developers; Copyright (c) 2015-2016 The Decred developers |
| `github.com/btcsuite/btclog` | `v1.0.0` | ISC | Copyright (c) 2013-2014 Conformal Systems LLC. |
| `github.com/cenkalti/backoff` | `v2.2.1+incompatible` | MIT | Copyright (c) 2014 Cenk Altı |
| `github.com/cespare/xxhash/v2` | `v2.3.0` | MIT | Copyright (c) 2016 Caleb Spare |
| `github.com/cloudflare/circl` | `v1.6.3` | BSD-3-Clause | Copyright (c) 2019 Cloudflare. All rights reserved.; Copyright (c) 2009 The Go Authors. All rights reserved. |
| `github.com/consensys/gnark-crypto` | `v0.20.1` | Apache-2.0 | Copyright 2020-2025 Consensys Software Inc. |
| `github.com/corpix/uarand` | `v0.2.0` | Unlicense | Public Domain (Unlicense; corpix) |
| `github.com/crate-crypto/go-eth-kzg` | `v1.5.0` | Apache-2.0 | Crate Crypto / go-eth-kzg Authors |
| `github.com/cronokirby/saferith` | `v0.33.0` | MIT / BSD-3-Clause | Copyright (c) 2021 Lúcás Meier; Copyright (c) 2009 The Go Authors. All rights reserved. |
| `github.com/davecgh/go-spew` | `v1.1.2-0.20180830191138-d8f796af33cc` | ISC | Copyright (c) 2012-2016 Dave Collins <dave@davec.name> |
| `github.com/decred/dcrd/crypto/blake256` | `v1.1.0` | ISC | Copyright (c) 2013-2017 The btcsuite developers; Copyright (c) 2015-2024 The Decred developers; Copyright (c) 2017 The Lightning Network Developers |
| `github.com/decred/dcrd/dcrec/secp256k1/v4` | `v4.4.1` | ISC | Copyright (c) 2013-2017 The btcsuite developers; Copyright (c) 2015-2024 The Decred developers; Copyright (c) 2017 The Lightning Network Developers |
| `github.com/dgraph-io/ristretto/v2` | `v2.4.0` | Apache-2.0 | © 2017-2025 Istari Digital, Inc. |
| `github.com/dgryski/go-rendezvous` | `v0.0.0-20200823014737-9f7001d12a5f` | MIT | Copyright (c) 2017-2020 Damian Gryski <damian@gryski.com> |
| `github.com/disintegration/imaging` | `v1.6.2` | MIT | Copyright (c) 2012 Grigory Dryapak |
| `github.com/dlclark/regexp2/v2` | `v2.5.2` | MIT | Copyright (c) Doug Clark |
| `github.com/domodwyer/mailyak/v3` | `v3.6.2` | MIT | Copyright (c) 2016 Dom Dwyer |
| `github.com/dop251/goja` | `v0.0.0-20260906210903-70ad66ec7ce4` | MIT | Copyright (c) 2016 Dmitry Panov; Copyright (c) 2012 Robert Krimen |
| `github.com/dunglas/httpsfv` | `v1.1.1` | BSD-3-Clause | Copyright (c) 2020 Kévin Dunglas. All rights reserved. |
| `github.com/dustin/go-humanize` | `v1.0.1` | MIT | Copyright (c) 2005-2008  Dustin Sallings <dustin@spy.net> |
| `github.com/emicklei/go-restful/v3` | `v3.13.0` | MIT | Copyright (c) 2012,2013 Ernest Micklei |
| `github.com/evanw/esbuild` | `v0.28.2` | MIT | Copyright (c) 2020 Evan Wallace |
| `github.com/fasthttp/websocket` | `v1.5.12` | BSD-2-Clause | Copyright (c) 2013 The Gorilla WebSocket Authors. All rights reserved. |
| `github.com/fatih/color` | `v1.19.0` | MIT | Copyright (c) 2013 Fatih Arslan |
| `github.com/flosch/pongo2` | `v0.0.0-20200913210552-0d938eb266f3` | MIT | Copyright (c) 2013-2014 Florian Schlachter |
| `github.com/fsnotify/fsnotify` | `v1.10.1` | BSD-3-Clause | Copyright © 2012 The Go Authors. All rights reserved.; Copyright © fsnotify Authors. All rights reserved. |
| `github.com/fxamacker/cbor/v2` | `v2.9.2` | MIT | Copyright (c) 2019-present Faye Amacker |
| `github.com/gabriel-vasile/mimetype` | `v1.4.15` | MIT | Copyright (c) 2018 Gabriel Vasile |
| `github.com/ganigeorgiev/fexpr` | `v0.6.0` | BSD-3-Clause | Copyright (c) 2022-present, Gani Georgiev |
| `github.com/go-faster/city` | `v1.0.1` | MIT | Copyright (c) 2018 tenfy |
| `github.com/go-faster/errors` | `v0.7.1` | BSD-3-Clause | Copyright (c) 2009 The Go Authors. All rights reserved. |
| `github.com/go-ini/ini` | `v1.67.0` | Apache-2.0 | Copyright 2014 Unknwon |
| `github.com/go-jose/go-jose/v4` | `v4.1.4` | Apache-2.0 | Copyright 2014 Square Inc. |
| `github.com/go-logr/logr` | `v1.4.3` | Apache-2.0 | Copyright 2023 The logr Authors. |
| `github.com/go-logr/stdr` | `v1.2.2` | Apache-2.0 | Copyright 2021 The logr Authors. |
| `github.com/go-openapi/jsonpointer` | `v0.22.5` | Apache-2.0 | Copyright 2015-2025 go-swagger maintainers; Copyright 2013 sigu-399 ( https://github.com/sigu-399 ) |
| `github.com/go-openapi/jsonreference` | `v0.21.5` | Apache-2.0 | Copyright 2015-2025 go-swagger maintainers; Copyright 2013 sigu-399 ( https://github.com/sigu-399 ) |
| `github.com/go-openapi/swag` | `v0.25.5` | Apache-2.0 | Copyright 2015-2025 go-swagger maintainers |
| `github.com/go-openapi/swag/cmdutils` | `v0.25.5` | Apache-2.0 | Copyright 2015-2025 go-swagger maintainers |
| `github.com/go-openapi/swag/conv` | `v0.25.5` | Apache-2.0 | Copyright 2015-2025 go-swagger maintainers |
| `github.com/go-openapi/swag/fileutils` | `v0.25.5` | Apache-2.0 | Copyright 2015-2025 go-swagger maintainers |
| `github.com/go-openapi/swag/jsonname` | `v0.25.5` | Apache-2.0 | Copyright 2015-2025 go-swagger maintainers |
| `github.com/go-openapi/swag/jsonutils` | `v0.25.5` | Apache-2.0 | Copyright 2015-2025 go-swagger maintainers |
| `github.com/go-openapi/swag/loading` | `v0.25.5` | Apache-2.0 | Copyright 2015-2025 go-swagger maintainers |
| `github.com/go-openapi/swag/mangling` | `v0.25.5` | Apache-2.0 | Copyright 2015-2025 go-swagger maintainers |
| `github.com/go-openapi/swag/netutils` | `v0.25.5` | Apache-2.0 | Copyright 2015-2025 go-swagger maintainers |
| `github.com/go-openapi/swag/stringutils` | `v0.25.5` | Apache-2.0 | Copyright 2015-2025 go-swagger maintainers |
| `github.com/go-openapi/swag/typeutils` | `v0.25.5` | Apache-2.0 | Copyright 2015-2025 go-swagger maintainers |
| `github.com/go-openapi/swag/yamlutils` | `v0.25.5` | Apache-2.0 | Copyright 2015-2025 go-swagger maintainers |
| `github.com/go-ozzo/ozzo-validation/v4` | `v4.3.0` | MIT | Copyright (c) 2016, Qiang Xue |
| `github.com/go-sourcemap/sourcemap` | `v2.1.4+incompatible` | BSD-2-Clause | Copyright (c) 2016 The github.com/go-sourcemap/sourcemap Contributors. |
| `github.com/go-viper/mapstructure/v2` | `v2.5.0` | MIT | Copyright (c) 2013 Mitchell Hashimoto |
| `github.com/go-webauthn/webauthn` | `v0.17.4` | BSD-3-Clause | Copyright (c) 2025 github.com/go-webauthn/webauthn authors. |
| `github.com/go-webauthn/x` | `v0.2.6` | BSD-3-Clause | Copyright (c) 2021-2023 github.com/go-webauthn authors. |
| `github.com/gofiber/schema` | `v1.7.1` | BSD-3-Clause | Copyright (c) 2023 The Gorilla Authors. All rights reserved. |
| `github.com/gofiber/utils/v2` | `v2.0.4` | MIT | Copyright (c) 2020-present Fenny and Contributors |
| `github.com/golang-jwt/jwt` | `v3.2.2+incompatible` | MIT | Copyright (c) 2012 Dave Grijalva; Copyright (c) 2021 golang-jwt maintainers |
| `github.com/golang-jwt/jwt/v4` | `v4.5.2` | MIT | Copyright (c) 2012 Dave Grijalva; Copyright (c) 2021 golang-jwt maintainers |
| `github.com/golang-jwt/jwt/v5` | `v5.3.1` | MIT | Copyright (c) 2012 Dave Grijalva; Copyright (c) 2021 golang-jwt maintainers |
| `github.com/google/flatbuffers` | `v25.12.19+incompatible` | Apache-2.0 | Google Inc. (FlatBuffers Authors) |
| `github.com/google/gnostic-models` | `v0.7.1` | Apache-2.0 | Copyright 2020 Google LLC. All Rights Reserved. |
| `github.com/google/go-cmp` | `v0.7.0` | BSD-3-Clause | Copyright (c) 2017 The Go Authors. All rights reserved. |
| `github.com/google/go-github/v84` | `v84.0.0` | BSD-3-Clause | Copyright (c) 2013 The go-github AUTHORS. All rights reserved. |
| `github.com/google/go-querystring` | `v1.2.0` | BSD-3-Clause | Copyright (c) 2013 Google. All rights reserved. |
| `github.com/google/go-tpm` | `v0.9.8` | Apache-2.0 | Copyright (c) 2014, Google LLC All rights reserved. |
| `github.com/google/pprof` | `v0.0.0-20260402051712-545e8a4df936` | Apache-2.0 | Copyright 2014 Google Inc. All Rights Reserved. |
| `github.com/google/uuid` | `v1.6.1-0.20241114170450-2d3c2a9cc518` | BSD-3-Clause | Copyright (c) 2009,2014 Google Inc. All rights reserved. |
| `github.com/gorilla/css` | `v1.0.1` | BSD-3-Clause | Copyright (c) 2023 The Gorilla Authors. All rights reserved. |
| `github.com/gorilla/rpc` | `v1.2.1` | BSD-3-Clause | Copyright (c) 2023 The Gorilla Authors. All rights reserved. |
| `github.com/gorilla/schema` | `v1.4.1` | BSD-3-Clause | Copyright (c) 2023 The Gorilla Authors. All rights reserved. |
| `github.com/gorilla/securecookie` | `v1.1.2` | BSD-3-Clause | Copyright (c) 2023 The Gorilla Authors. All rights reserved. |
| `github.com/gorilla/sessions` | `v1.4.0` | BSD-3-Clause | Copyright (c) 2024 The Gorilla Authors. All rights reserved. |
| `github.com/grandcat/zeroconf` | `v1.0.0` | MIT | Copyright (c) 2016 Stefan Smarzly; Copyright (c) 2014 Oleksandr Lobunets |
| `github.com/gtank/merlin` | `v0.1.1` | BSD-3-Clause | Copyright (c) 2019 George Tankersley; Copyright (c) 2019 Henry de Valence |
| `github.com/gtank/ristretto255` | `v0.2.0` | BSD-3-Clause | Copyright (c) 2009 The Go Authors. All rights reserved.; Copyright (c) 2017 George Tankersley. All rights reserved.; Copyright (c) 2019 Henry de Valence. All rights reserved. |
| `github.com/hanzo-ds/go` | `v1.0.1` | Apache-2.0 | Copyright 2016-2023 ClickHouse, Inc. |
| `github.com/hanzo-ds/native` | `v0.72.0` | Apache-2.0 | Copyright 2016-2023 ClickHouse, Inc. |
| `github.com/hanzoai/flags/go` | `v0.1.1` | MIT | Copyright (c) 2026 Hanzo AI, Inc. |
| `github.com/hanzoai/go-openai` | `v1.41.0` | Apache-2.0 | Alexander Baranov (sashabaranov/go-openai) and Hanzo AI, Inc. |
| `github.com/hanzoai/goauthorizenet` | `v1.0.0` | MIT | Copyright (c) 2018 Hanzo Inc, 2016 Hunter Long |
| `github.com/hanzoai/gochimp3` | `v1.0.0` | MIT | Copyright (c) 2016 Ryan Neal, Zach Kelling |
| `github.com/hanzoai/ha` | `v0.2.0` | Apache-2.0 | Copyright 2026 Hanzo AI, Inc. |
| `github.com/hanzoai/personas` | `v1.3.2` | Apache-2.0 OR MIT | Copyright (c) 2025-2026, Hanzo AI, Inc. |
| `github.com/hanzoai/pubsub-go` | `v1.53.0` | Apache-2.0 | Copyright 2012-2023 The NATS Authors; Copyright (c) 2024-2026 Hanzo AI, Inc. |
| `github.com/hanzoai/search-go` | `v0.36.0` | MIT | Copyright (c) 2020-2025 Meili SAS |
| `github.com/hanzoai/sendgrid-go` | `v1.3.1` | MIT | Copyright (c) 2013-2018 SendGrid, Inc. |
| `github.com/hanzokv/go/v9` | `v9.22.0` | BSD-2-Clause | Copyright (c) 2013 The github.com/redis/go-redis Authors. |
| `github.com/hanzos3/crc64nvme` | `v1.1.2` | Apache-2.0 | Copyright (c) 2025 Minio Inc. All rights reserved. |
| `github.com/hanzos3/go` | `v1.0.3` | Apache-2.0 | Copyright 2017-2020 MinIO, Inc. |
| `github.com/hanzos3/md5-simd` | `v1.1.3` | Apache-2.0 / BSD-3-Clause | Copyright (c) 2009 The Go Authors. All rights reserved. |
| `github.com/hashicorp/golang-lru/v2` | `v2.0.7` | MPL-2.0 | Copyright (c) 2014 HashiCorp, Inc. |
| `github.com/holiman/uint256` | `v1.3.2` | BSD-3-Clause | Copyright 2020 uint256 Authors |
| `github.com/icrowley/fake` | `v0.0.0-20240710202011-f797eb4a99c0` | MIT | Copyright (c) 2014 Dmitry Afanasyev |
| `github.com/jackc/pgpassfile` | `v1.0.0` | MIT | Copyright (c) 2019 Jack Christensen |
| `github.com/jackc/pgservicefile` | `v0.0.0-20240606120523-5a60cdf6a761` | MIT | Copyright (c) 2020 Jack Christensen |
| `github.com/jackc/pgx/v5` | `v5.13.0` | MIT | Copyright (c) 2013-2021 Jack Christensen |
| `github.com/jackc/puddle/v2` | `v2.2.3` | MIT | Copyright (c) 2018 Jack Christensen |
| `github.com/json-iterator/go` | `v1.1.13-0.20220915233716-71ac16282d12` | MIT | Copyright (c) 2016 json-iterator |
| `github.com/keighl/mandrill` | `v0.0.0-20170605120353-1775dd4b3b41` | BSD-2-Clause | Copyright (c) 2015 keighl. |
| `github.com/klauspost/compress` | `v1.20.0` | Apache-2.0 OR MIT | Copyright (c) 2012 The Go Authors. All rights reserved.; Copyright (c) 2019 Klaus Post. All rights reserved.; Copyright 2016-2017 The New York Times Company (+3 more; see module LICENSE) |
| `github.com/klauspost/cpuid/v2` | `v2.3.0` | MIT | Copyright (c) 2015 Klaus Post |
| `github.com/klauspost/crc32` | `v1.3.0` | BSD-3-Clause | Copyright (c) 2012 The Go Authors. All rights reserved. |
| `github.com/lib/pq` | `v1.12.3` | MIT | Copyright (c) 2011-2013, 'pq' Contributors. Portions Copyright (c) 2011 Blake Mizerany |
| `github.com/luxfi/accel` | `v1.3.2` | BSD-3-Clause | Copyright (c) 2024, Lux Partners Limited |
| `github.com/luxfi/age` | `v1.6.0` | BSD-3-Clause | Copyright 2019 The age Authors; Copyright 2019 Google LLC; Copyright 2022 Filippo Valsorda |
| `github.com/luxfi/cache` | `v1.3.5` | BSD-3-Clause | Copyright (c) 2024, Lux Industries Inc |
| `github.com/luxfi/consensus` | `v1.36.95` | Lux Ecosystem License v1.2 | Copyright (c) 2020-2025 Lux Industries Inc. |
| `github.com/luxfi/constants` | `v1.6.4` | BSD-3-Clause | Copyright (c) 2024, Lux Partners Limited |
| `github.com/luxfi/container` | `v0.2.2` | BSD-3-Clause | Copyright (c) 2024, Lux Partners Limited |
| `github.com/luxfi/corona` | `v0.10.4` | Lux Ecosystem License v1.2 | Copyright (c) 2020-2025 Lux Industries Inc. |
| `github.com/luxfi/crypto` | `v1.20.10` | Lux Ecosystem License v1.2 | Copyright (c) 2020-2025 Lux Industries Inc. |
| `github.com/luxfi/crypto/ipa` | `v1.2.4` | BSD-3-Clause / Apache-2.0 OR MIT | Copyright (C) 2020-2025, Lux Industries, Inc.; Copyright (c) 2023 Crate Crypto |
| `github.com/luxfi/dkg` | `v0.5.0` | BSD-3-Clause | Copyright (C) 2025-2026, Lux Industries Inc. All rights reserved. |
| `github.com/luxfi/geth` | `v1.20.3` | LGPL-3.0 (library) / GPL-3.0 (CLI) / BSD-3-Clause (Lux) | Copyright (C) 2020-2025 Lux Industries Inc.; Copyright 2013-2025 The go-ethereum Authors |
| `github.com/luxfi/ids` | `v1.3.4` | BSD-3-Clause | Copyright (C) 2020-2025, Lux Industries Inc. |
| `github.com/luxfi/kms` | `v1.12.27` | Lux Ecosystem License v1.2 | Copyright (c) 2020-2025 Lux Industries Inc. |
| `github.com/luxfi/lattice/v7` | `v7.1.7` | Lux Ecosystem License v1.2 | Copyright (c) 2020-2025 Lux Industries Inc. |
| `github.com/luxfi/lens` | `v0.2.1` | Apache-2.0 | Copyright (C) 2025-2026, Lux Industries Inc. All rights reserved. |
| `github.com/luxfi/log` | `v1.6.3` | BSD-3-Clause | Copyright (c) 2024, Lux Industries Inc |
| `github.com/luxfi/magnetar` | `v1.4.1` | Apache-2.0 | Copyright 2025-2026 Lux Industries Inc. |
| `github.com/luxfi/math` | `v1.5.1` | BSD-3-Clause | Copyright (c) 2024, Lux Partners Limited |
| `github.com/luxfi/math/big` | `v0.1.0` | BSD-3-Clause (parent module luxfi/math) | Copyright (C) 2019-2025, Lux Industries Inc. All rights reserved. |
| `github.com/luxfi/mdns` | `v0.2.1` | BSD-3-Clause | Copyright (C) 2025, Lux Industries Inc. All rights reserved. |
| `github.com/luxfi/metric` | `v1.11.3` | BSD-3-Clause | Copyright (C) 2020-2025, Lux Industries Inc. |
| `github.com/luxfi/mlwe` | `v0.3.0` | Apache-2.0 | Copyright 2025-2026 Lux Industries Inc. |
| `github.com/luxfi/mock` | `v0.1.1` | MIT | Copyright (C) 2019-2024, Lux Industries Inc. All rights reserved. |
| `github.com/luxfi/pq` | `v1.1.2` | MIT | Copyright (c) 2026 Lux Industries Inc. |
| `github.com/luxfi/pulsar` | `v1.9.2` | Apache-2.0 | Copyright 2025-2026 Lux Industries Inc. |
| `github.com/luxfi/sampler` | `v1.1.0` | BSD-3-Clause | Copyright (C) 2019-2026, Lux Industries, Inc. |
| `github.com/luxfi/threshold` | `v1.12.16` | Lux Ecosystem License v1.2 | Copyright (c) 2020-2025 Lux Industries Inc. |
| `github.com/luxfi/trace` | `v1.4.0` | BSD-3-Clause | Copyright (C) 2020-2025, Lux Industries, Inc. |
| `github.com/luxfi/zap` | `v1.2.11` | BSD-3-Clause | Copyright (C) 2025, Lux Industries Inc. All rights reserved. |
| `github.com/luxfi/zapdb` | `v1.10.6` | Apache-2.0 | Copyright (c) 2017-2025 Istari Digital, Inc. (formerly Dgraph Labs, Inc.) and Contributors; Copyright (c) 2024-2026 Lux Industries Inc. |
| `github.com/luxwallet/connect/go` | `v0.1.4` | MIT | Copyright (c) 2026 Lux Industries Inc. |
| `github.com/Machiel/slugify` | `v1.0.1` | MIT | Copyright (c) 2015 Machiel Molenaar |
| `github.com/mattn/go-colorable` | `v0.1.15` | MIT | Copyright (c) 2016 Yasuhiro Matsumoto |
| `github.com/mattn/go-isatty` | `v0.0.22` | MIT | Copyright (c) Yasuhiro MATSUMOTO <mattn.jp@gmail.com> |
| `github.com/mholt/binding` | `v0.3.0` | MIT | Copyright (c) 2014 Matt |
| `github.com/microcosm-cc/bluemonday` | `v1.0.27` | BSD-3-Clause | Copyright (c) 2014, David Kitchen <david@buro9.com> |
| `github.com/miekg/dns` | `v1.1.72` | BSD-3-Clause | Copyright (c) 2009, The Go Authors. Extensions copyright (c) 2011, Miek Gieben. |
| `github.com/mimoo/StrobeGo` | `v0.0.0-20220103164710-9a04d6ca976b` | Apache-2.0 | Copyright 2014 The Go Authors. All rights reserved. |
| `github.com/modern-go/concurrent` | `v0.0.0-20180306012644-bacd9c7ef1dd` | Apache-2.0 | modern-go Authors (Tao Wen) |
| `github.com/modern-go/reflect2` | `v1.0.3-0.20250322232337-35a7c28c31ee` | Apache-2.0 | modern-go Authors (Tao Wen) |
| `github.com/molecule-man/go-brrr` | `v1.0.1` | MIT | Copyright (c) 2026 Andrii Berezhynskyi |
| `github.com/montanaflynn/stats` | `v0.9.0` | MIT | Copyright (c) 2014-2026 Montana Flynn (https://montanaflynn.com) |
| `github.com/mr-tron/base58` | `v1.3.0` | MIT | Copyright (c) 2017 Denis Subbotin; Copyright (c) 2017 Nika Jones; Copyright (c) 2017 Philip Schlump (+1 more; see module LICENSE) |
| `github.com/munnerz/goautoneg` | `v0.0.0-20191010083416-a7dc8b61c822` | BSD-3-Clause | Copyright (c) 2011, Open Knowledge Foundation Ltd. |
| `github.com/nats-io/nats.go` | `v1.50.0` | Apache-2.0 | Copyright 2016-2023 The NATS Authors |
| `github.com/nats-io/nkeys` | `v0.4.15` | Apache-2.0 | Copyright 2018 The NATS Authors |
| `github.com/nats-io/nuid` | `v1.0.1` | Apache-2.0 | Copyright 2016-2019 The NATS Authors |
| `github.com/netlify/netlify-go` | `v0.1.11` | MIT | Copyright (c) 2014 Mathias Biilmann Christensen |
| `github.com/oasisprotocol/curve25519-voi` | `v0.0.0-20251114093237-2ab5a27a1729` | BSD-3-Clause | Copyright (c) 2016-2019 isis agora lovecruft. All rights reserved.; Copyright (c) 2016-2019 Henry de Valence. All rights reserved.; Copyright (c) 2014, 2015, 2016, 2019 The Go Authors. All rights reserved. (+4 more; see module LICENSE) |
| `github.com/op/go-logging` | `v0.0.0-20160315200505-970db520ece7` | BSD-3-Clause | Copyright (c) 2013 Örjan Persson. All rights reserved. |
| `github.com/oschwald/maxminddb-golang` | `v1.13.0` | ISC | Copyright (c) 2015, Gregory J. Oschwald <oschwald@gmail.com> |
| `github.com/pariz/gountries` | `v0.1.6` | MIT | Copyright (c) 2016 Pär Karlsson |
| `github.com/paulmach/orb` | `v0.13.0` | MIT | Copyright (c) 2017 Paul Mach |
| `github.com/philhofer/fwd` | `v1.2.0` | MIT | Copyright (c) 2014-2015, Philip Hofer |
| `github.com/pierrec/lz4/v4` | `v4.1.27` | BSD-3-Clause | Copyright (c) 2015, Pierre Curto |
| `github.com/plaid/plaid-go/v15` | `v15.3.0` | MIT | Copyright (c) 2014-2021 Plaid Inc. <support@plaid.com> |
| `github.com/pmezard/go-difflib` | `v1.0.1-0.20181226105442-5d4384ee4fb2` | BSD-3-Clause | Copyright (c) 2013, Patrick Mezard |
| `github.com/pquerna/otp` | `v1.5.0` | Apache-2.0 | Copyright (c) 2014, Paul Querna |
| `github.com/prometheus/client_golang` | `v1.23.2` | Apache-2.0 | Copyright 2012-2015 The Prometheus Authors; Copyright 2013-2015 Blake Mizerany, Björn Rabenstein; Copyright 2010 The Go Authors |
| `github.com/prometheus/client_model` | `v0.6.2` | Apache-2.0 | Copyright 2012-2015 The Prometheus Authors |
| `github.com/prometheus/common` | `v0.68.0` | Apache-2.0 | Copyright 2015 The Prometheus Authors |
| `github.com/prometheus/otlptranslator` | `v1.0.0` | Apache-2.0 | Copyright 2025 The Prometheus Authors |
| `github.com/quic-go/qpack` | `v0.6.0` | MIT | Copyright 2019 Marten Seemann |
| `github.com/quic-go/quic-go` | `v0.62.0` | MIT | Copyright (c) 2016 the quic-go authors & Google, Inc. |
| `github.com/quic-go/webtransport-go` | `v0.13.0` | MIT | Copyright 2022 Marten Seemann |
| `github.com/robfig/cron/v3` | `v3.0.1` | MIT | Copyright (C) 2012 Rob Figueiredo |
| `github.com/rs/xid` | `v1.6.0` | MIT | Copyright (c) 2015 Olivier Poitrey <rs@dailymotion.com> |
| `github.com/ryanuber/go-glob` | `v1.0.0` | MIT | Copyright (c) 2014 Ryan Uber |
| `github.com/savsgio/gotils` | `v0.0.0-20240704082632-aef3928b8a38` | Apache-2.0 | Copyright 2020-present Sergio Andres Virviescas Santana |
| `github.com/segmentio/asm` | `v1.2.1` | MIT | Copyright 2023 Segment |
| `github.com/sendgrid/rest` | `v2.6.9+incompatible` | MIT | Copyright (C) 2022, Twilio SendGrid, Inc. <help@twilio.com> |
| `github.com/shopspring/decimal` | `v1.4.0` | MIT | Copyright (c) 2015 Spring, Inc.; Copyright (c) 2013 Oguz Bilgic |
| `github.com/sirupsen/logrus` | `v1.9.4` | MIT | Copyright (c) 2014 Simon Eskildsen |
| `github.com/speps/go-hashids` | `v2.0.0+incompatible` | MIT | Copyright (c) 2014 Remi Gillig |
| `github.com/spf13/cast` | `v1.10.0` | MIT | Copyright (c) 2014 Steve Francia |
| `github.com/spf13/cobra` | `v1.10.2` | Apache-2.0 | Copyright 2013-2023 The Cobra Authors |
| `github.com/spf13/pflag` | `v1.0.10` | BSD-3-Clause | Copyright (c) 2012 Alex Ogier. All rights reserved.; Copyright (c) 2012 The Go Authors. All rights reserved. |
| `github.com/square/square-go-sdk/v3` | `v3.0.1` | Apache-2.0 | Copyright 2024 Square, Inc. |
| `github.com/stretchr/testify` | `v1.12.1` | MIT | Copyright (c) 2012-2020 Mat Ryer, Tyler Bunnell and contributors. |
| `github.com/supranational/blst` | `v0.3.16` | Apache-2.0 | Copyright Supranational LLC |
| `github.com/tinylib/msgp` | `v1.6.4` | MIT | Copyright (c) 2014 Philip Hofer |
| `github.com/twmb/franz-go` | `v1.21.5` | BSD-3-Clause | Copyright 2020, Travis Bischel. |
| `github.com/twmb/franz-go/pkg/kmsg` | `v1.13.1` | BSD-3-Clause | Copyright 2020, Travis Bischel. |
| `github.com/valyala/bytebufferpool` | `v1.0.0` | MIT | Copyright (c) 2016 Aliaksandr Valialkin, VertaMedia |
| `github.com/valyala/fasthttp` | `v1.74.0` | MIT | Copyright (c) 2015-present Aliaksandr Valialkin, VertaMedia, Kirill Danshin, Erik Dubbelboer, FastHTTP Authors |
| `github.com/x448/float16` | `v0.8.4` | MIT | Copyright (c) 2019 Montgomery Edwards⁴⁴⁸ and Faye Amacker |
| `github.com/zeebo/blake3` | `v0.2.4` | CC0-1.0 | Public Domain (CC0-1.0; Jeff Wendling) |
| `go.opentelemetry.io/auto/sdk` | `v1.2.1` | Apache-2.0 | Copyright The OpenTelemetry Authors |
| `go.opentelemetry.io/otel` | `v1.44.0` | Apache-2.0 / BSD-3-Clause | Copyright The OpenTelemetry Authors; Copyright 2009 The Go Authors. |
| `go.opentelemetry.io/otel/exporters/prometheus` | `v0.65.0` | Apache-2.0 / BSD-3-Clause | Copyright The OpenTelemetry Authors; Copyright 2009 The Go Authors. |
| `go.opentelemetry.io/otel/log` | `v0.20.0` | Apache-2.0 / BSD-3-Clause | Copyright The OpenTelemetry Authors; Copyright 2009 The Go Authors. |
| `go.opentelemetry.io/otel/metric` | `v1.44.0` | Apache-2.0 / BSD-3-Clause | Copyright The OpenTelemetry Authors; Copyright 2009 The Go Authors. |
| `go.opentelemetry.io/otel/sdk` | `v1.44.0` | Apache-2.0 / BSD-3-Clause | Copyright The OpenTelemetry Authors; Copyright 2009 The Go Authors. |
| `go.opentelemetry.io/otel/sdk/log` | `v0.20.0` | Apache-2.0 / BSD-3-Clause | Copyright The OpenTelemetry Authors; Copyright 2009 The Go Authors. |
| `go.opentelemetry.io/otel/sdk/metric` | `v1.44.0` | Apache-2.0 / BSD-3-Clause | Copyright The OpenTelemetry Authors; Copyright 2009 The Go Authors. |
| `go.opentelemetry.io/otel/trace` | `v1.44.0` | Apache-2.0 / BSD-3-Clause | Copyright The OpenTelemetry Authors; Copyright 2009 The Go Authors. |
| `go.uber.org/atomic` | `v1.11.0` | MIT | Copyright (c) 2016 Uber Technologies, Inc. |
| `go.uber.org/mock` | `v0.6.0` | Apache-2.0 | Copyright 2010 Google Inc. |
| `go.yaml.in/yaml/v2` | `v2.4.4` | Apache-2.0 OR MIT | Copyright (c) 2006 Kirill Simonov |
| `go.yaml.in/yaml/v3` | `v3.0.5` | Apache-2.0 / MIT | Copyright 2011-2016 Canonical Ltd.; Copyright (c) 2006-2011 Kirill Simonov |
| `golang.org/x/crypto` | `v0.58.0` | BSD-3-Clause | Copyright 2009 The Go Authors. |
| `golang.org/x/exp` | `v0.0.0-20260529124908-c761662dc8c9` | BSD-3-Clause | Copyright 2009 The Go Authors. |
| `golang.org/x/image` | `v0.48.0` | BSD-3-Clause | Copyright 2009 The Go Authors. |
| `golang.org/x/net` | `v0.61.0` | BSD-3-Clause | Copyright 2009 The Go Authors. |
| `golang.org/x/oauth2` | `v0.37.0` | BSD-3-Clause | Copyright 2009 The Go Authors. |
| `golang.org/x/sync` | `v0.25.0` | BSD-3-Clause | Copyright 2009 The Go Authors. |
| `golang.org/x/sys` | `v0.50.0` | BSD-3-Clause | Copyright 2009 The Go Authors. |
| `golang.org/x/term` | `v0.47.0` | BSD-3-Clause | Copyright 2009 The Go Authors. |
| `golang.org/x/text` | `v0.44.0` | BSD-3-Clause | Copyright 2009 The Go Authors. |
| `golang.org/x/time` | `v0.15.0` | BSD-3-Clause | Copyright 2009 The Go Authors. |
| `gonum.org/v1/gonum` | `v0.17.0` | BSD-3-Clause | Copyright ©2013 The Gonum Authors. All rights reserved. |
| `google.golang.org/protobuf` | `v1.36.12` | BSD-3-Clause | Copyright (c) 2018 The Go Authors. All rights reserved. |
| `gopkg.in/evanphx/json-patch.v4` | `v4.13.0` | BSD-3-Clause | Copyright (c) 2014, Evan Phoenix |
| `gopkg.in/inf.v0` | `v0.9.1` | BSD-3-Clause | Copyright (c) 2012 Péter Surányi; Portions Copyright (c) 2009 The Go Authors |
| `gopkg.in/natefinch/lumberjack.v2` | `v2.2.1` | MIT | Copyright (c) 2014 Nate Finch |
| `gopkg.in/yaml.v2` | `v2.4.0` | Apache-2.0 OR MIT | Copyright (c) 2006 Kirill Simonov |
| `gopkg.in/yaml.v3` | `v3.0.1` | Apache-2.0 / MIT | Copyright 2011-2016 Canonical Ltd.; Copyright (c) 2006-2011 Kirill Simonov |
| `hanzo.ai/account` | `v0.3.4` | Apache-2.0 OR MIT | Copyright (c) 2026, Hanzo AI, Inc. |
| `hanzo.ai/agent` | `v1.0.17` | MIT | Copyright (c) 2025 OpenAI; Copyright (c) 2025 Hanzo Industries, Inc |
| `hanzo.ai/ai` | `v1.833.391` | Apache-2.0 | Copyright (c) 2022-2026 Hanzo AI, Inc.; Copyright 2023 The OpenAgent Authors. All Rights Reserved. |
| `hanzo.ai/authz` | `v1.10.48` | Apache-2.0 | Copyright (c) The Casbin Organization |
| `hanzo.ai/base` | `v1.5.112` | MIT | Copyright (c) 2022 - present, Gani Georgiev |
| `hanzo.ai/cek` | `v0.2.12` | MIT | Copyright (c) 2026 Hanzo AI Inc. |
| `hanzo.ai/commerce` | `v1.50.297` | Apache-2.0 OR MIT | Copyright (c) 2014-present Hanzo AI, Inc. |
| `hanzo.ai/csqlite` | `v0.1.4` | MIT | Copyright (c) 2014 Yasuhiro Matsumoto |
| `hanzo.ai/dbx` | `v1.17.6` | MIT | Copyright (c) 2016, Qiang Xue |
| `hanzo.ai/decimal` | `v0.1.3` | Apache-2.0 OR MIT | Copyright (c) 2026, Hanzo AI, Inc. |
| `hanzo.ai/doctype` | `v0.1.6` | Apache-2.0 OR MIT | Copyright (c) 2026-present Hanzo AI, Inc. |
| `hanzo.ai/framework` | `v0.1.14` | Apache-2.0 OR MIT | Copyright (c) 2026-present Hanzo AI, Inc. |
| `hanzo.ai/iam` | `v1.34.208` | Apache-2.0 OR MIT | Copyright (c) 2024-2026 Hanzo AI, Inc. |
| `hanzo.ai/money` | `v0.2.6` | Apache-2.0 OR MIT | Copyright (c) 2026, Hanzo AI, Inc. |
| `hanzo.ai/namespace` | `v1.2.1` | MIT | Copyright (c) 2026 Hanzo AI Inc. |
| `hanzo.ai/o11y` | `v1.5.101` | MIT | Copyright (c) 2020-present SigNoz Inc. |
| `hanzo.ai/orm` | `v0.6.49` | MIT | Copyright (c) 2026 Hanzo AI Inc. |
| `hanzo.ai/outbound` | `v1.0.1` | Apache-2.0 OR MIT | Copyright (c) 2026 Hanzo AI, Inc. |
| `hanzo.ai/plugin` | `v0.1.2` | Apache-2.0 OR MIT (Hanzo AI) | Copyright (c) 2026 Hanzo AI, Inc. |
| `hanzo.ai/sqlcipher` | `v0.1.2` | BSD-3-Clause | Copyright (c) 2008-2023, ZETETIC LLC |
| `hanzo.ai/sqlite` | `v0.5.12` | Apache-2.0 OR MIT | Copyright (c) 2026, Hanzo AI, Inc. |
| `hanzo.ai/tasks` | `v1.53.18` | MIT | Copyright (c) 2025 Temporal Technologies Inc.  All rights reserved.; Copyright (c) 2020 Uber Technologies, Inc. |
| `hanzo.ai/types` | `v0.1.2` | MIT | Copyright (c) 2026 Hanzo AI Inc. |
| `hanzo.ai/vfs` | `v0.7.2` | Apache-2.0 | Copyright 2026 Hanzo AI, Inc. |
| `k8s.io/api` | `v0.36.2` | Apache-2.0 | Copyright 2021 The Kubernetes Authors. |
| `k8s.io/apimachinery` | `v0.36.2` | Apache-2.0 | Copyright 2021 The Kubernetes Authors. |
| `k8s.io/client-go` | `v0.36.2` | Apache-2.0 | Copyright 2021 The Kubernetes Authors. |
| `k8s.io/klog/v2` | `v2.140.0` | Apache-2.0 | Copyright 2021 The Kubernetes Authors. |
| `k8s.io/kube-openapi` | `v0.0.0-20260330154417-16be699c7b31` | Apache-2.0 | Copyright 2018 The Kubernetes Authors. |
| `k8s.io/utils` | `v0.0.0-20260319190234-28399d86e0b5` | Apache-2.0 | Copyright 2021 The Kubernetes Authors. |
| `sigs.k8s.io/json` | `v0.0.0-20250730193827-2d320260d730` | Apache-2.0 / BSD-3-Clause | Copyright (c) 2009 The Go Authors. All rights reserved. |
| `sigs.k8s.io/randfill` | `v1.0.0` | Apache-2.0 | Copyright 2014 The gofuzz Authors; Copyright 2025 The Kubernetes Authors |
| `sigs.k8s.io/structured-merge-diff/v6` | `v6.3.2` | Apache-2.0 | Copyright 2018 The Kubernetes Authors. |
| `sigs.k8s.io/yaml` | `v1.6.0` | Apache-2.0 OR MIT | Copyright (c) 2014 Sam Ghods; Copyright (c) 2012 The Go Authors; Copyright 2011-2016 Canonical Ltd.; Copyright (c) 2006-2011 Kirill Simonov |
| `zap-proto.io/fiber/v3` | `v3.4.2` | MIT | Copyright (c) 2019-present Fenny and Contributors |
| `zap-proto.io/go` | `v1.9.5` | BSD-3-Clause | Copyright (C) 2025, Lux Industries Inc. All rights reserved. |
| `zap-proto.io/http` | `v0.3.13` | Apache-2.0 OR MIT | Copyright (c) The ZAP Protocol Authors |
| `zap-proto.io/mcp` | `v1.0.7` | Apache-2.0 OR MIT | Copyright (c) The ZAP Protocol Authors. |
| `zap-proto.io/md` | `v0.1.1` | Apache-2.0 OR MIT | Copyright (c) The ZAP Protocol Authors. |
| `zap-proto.io/zip` | `v1.37.50` | MIT | Copyright (c) 2025 - present, Hanzo AI, Inc. |
