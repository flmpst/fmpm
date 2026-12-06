module codeberg.org/flmp/fmpm

go 1.19

require (
	codeberg.org/flmp/libsolver v2.0.0
	github.com/BurntSushi/toml v1.4.0
	github.com/ProtonMail/go-crypto v0.0.0-20230124153114-0acdc8ae009b
	github.com/klauspost/compress v1.17.11
	github.com/ulikunitz/xz v0.5.12
	modernc.org/sqlite v1.34.0
)

replace codeberg.org/flmp/libsolver => ../libsolver-v2
