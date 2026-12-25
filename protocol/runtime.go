package protocol

// RuntimePin describes the official npm platform archive for the compiled-in
// Codex adapter. The registry's SHA-512 integrity and the exact downloaded
// archive's SHA-256 and size are pinned alongside the extracted tree's SHA-256.
type RuntimePin struct {
	Platform, Target, Integrity, SHA256 string
	Size                                int64
	TreeSHA256                          string
}

var runtimePins = map[string]RuntimePin{
	"windows/x64": {"win32-x64", "x86_64-pc-windows-msvc",
		"48pULjlTwpBZ/TfbOnpnmloHaTQAYELbaiKHEX7qmrtLFIcnPigaNN3omyetPdAuvrRXrmNFRlKfvQme19ZmRA==",
		"4e45a12e8711a35ba9de65b45c49dc400e67a8bd0e2c18a7793673bddbe67b0d", 196154811,
		"b0c1ccb53dff8643e0a7c8fb4bdeea612ce0bbcc1ffd0930ed0fa2bcc3523efe"},
	"macos/arm64": {"darwin-arm64", "aarch64-apple-darwin",
		"B239wE7pGeOmjylfqLymDIwuL4QgQR7pQZc5phHpZ3t8UVkno9AS3dNPEprm7AzZHw3kf2I6Uf+uOFfjGegELQ==",
		"49db4f169ecb69222b4bc20748e3b71eb8d8310dc497560b4ee3262cb076de51", 160466396,
		"9daa3293b6b407f73dbd02f3485a465839938c908ed4b1c1a6ed94241ac47d05"},
	"macos/x64": {"darwin-x64", "x86_64-apple-darwin",
		"hrL9NQwH9E0WqK8Yofqe6fipE1XDSXx/C2fwSOagXdTRcjYXOrfQ9fSCKaKZXr/xm43ATdsRSjGGAn8IJhGmhA==",
		"ae1938be915f6a12aedad126a622d97448065d0e9a57c94f1ef81823495b23d3", 170474941,
		"0beee4c02c3f80e1b80c7e3792f9e7f8835ea892bb0da888269d40f853f9c2b5"},
	"linux/x64": {"linux-x64", "x86_64-unknown-linux-musl",
		"YJq6Wz3PFXV5LZ0OQc3/o+gpM3pLmQ/8n8uM2zF/m0O/8zED+uSPT8Ln1KGRrqR8Q6eon9YdWlhueAunVTZ+eg==",
		"48a5ee5dba98c7745a48b8d72af84f91880fec5856269627328fd564f60d41a7", 174429086,
		"c9affb896e1d26645a3e208c4d0361f9421919828623ee880a7e42cc60b8708e"},
	"linux/arm64": {"linux-arm64", "aarch64-unknown-linux-musl",
		"qLH5VdeTkPlknWgKkU11IlGMyyxKXp9vcj65libT3Zp4P3Kt7gEbK4YDXlDBqWtA09+fGnIUpWERs6BaNo86DA==",
		"426f39a5b6200ae6706a137a141912c8ebbdbdfc62021999d681c1fd39928a2a", 178904250,
		"91100483f385bac4b487d4c9f21c62f5683073ec139ad3bc3da87e2deff00b2a"},
}

func RuntimeFor(os, arch string) (RuntimePin, bool) {
	if os == "darwin" {
		os = "macos"
	}
	if arch == "amd64" {
		arch = "x64"
	}
	pin, ok := runtimePins[os+"/"+arch]
	return pin, ok
}
