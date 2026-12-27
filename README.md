# grabz

URL から動画をダウンロードする Go 製の CLI です。HLS（`.m3u8`）と通常のファイルに対応します。

## 概要・特徴

- HLS（VOD とライブ）と直接ダウンロードを URL から自動判別します（`--type` で強制可）。
- `-j` で並列ダウンロード。直接ダウンロードは Range 対応サーバーなら分割して並列取得し、HLS（VOD）はセグメントを並列取得して順に書き出します。
- HLS: マスタープレイリストの画質選択（`--quality`）、AES-128 暗号化、fMP4、BYTERANGE、別ファイルの音声トラックに対応します。SAMPLE-AES など非対応の暗号化は、ダウンロード前にエラー（終了コード 4）にします。画像（PNG・JPEG・GIF・BMP）を先頭に付けて画像に見せかけた MPEG-TS のセグメントは、画像部分を取り除いて保存します。
- ライブ HLS の録画。
- 任意で ffmpeg による remux（`--remux`）。
- `--progress json` で NDJSON のイベントを標準出力に出せるため、外部プログラムから扱えます。
- 途中で失敗した場合は `.part` ファイルを残さず削除します（ライブ録画と、サイズ不明の直接ダウンロードの SIGINT・切断を除く。後述）。レジュームはしません。
- Linux のバイナリは libc に依存しない静的リンクです（CGO 無効）。この保証は Linux のバイナリにのみ当てはまります。

## インストール

### GitHub Releases

[Releases](https://github.com/u1aryz/grabz/releases) から OS・アーキテクチャに合うアーカイブ（Windows は zip、それ以外は tar.gz）をダウンロードして展開し、`grabz` を PATH の通った場所に置きます。`checksums.txt` で検証できます。

### go install

```sh
go install github.com/u1aryz/grabz/cmd/grabz@latest
```

### mise

```sh
mise use -g github:u1aryz/grabz
```

## 必要なもの

通常のダウンロードに外部プログラムは不要です。`--remux` を使うときだけ ffmpeg が必要です。`PATH` から探すか、`--ffmpeg`（または環境変数 `GRABZ_FFMPEG`）でパスを指定します。

## 使い方

```sh
# HLS（出力名を省略すると URL のパスから決まる）
grabz https://example.com/video/index.m3u8

# 直接ダウンロード
grabz -o movie.mp4 https://example.com/movie.mp4

# Referer と任意のヘッダー（-H は複数指定可）
grabz --referer https://example.com/ -H "Cookie: a=b" -H "X-Token: abc" https://example.com/index.m3u8

# 並列数を 8 にする
grabz -j 8 https://example.com/movie.mp4

# ffmpeg で remux して MP4 にする（拡張子でコンテナを選ぶ）
grabz --remux -o out.mp4 https://example.com/index.m3u8

# HLS の画質を確認する
grabz --list https://example.com/master.m3u8

# 高さ 720 以下で最大の画質 / 最低画質
grabz --quality 720 https://example.com/master.m3u8
grabz --quality worst https://example.com/master.m3u8

# ライブを最大 1 時間録画する
grabz --duration 1h -o live.ts https://example.com/live.m3u8
```

動作の要点:

- 出力名: `-o` を省略すると URL パスの拡張子を除いたファイル名になり、取れない場合や、その名前が制御文字や Windows で使えない文字（`<>:"/\|?*`）を含むか Windows の予約名（`CON`、`NUL`、`COM1` など）である場合は `grabz-YYYYMMDD-HHMMSS` になります。親ディレクトリは作成します。既存ファイルは `--force` なしではエラー（終了コード 2）です。
- 書き込みは `<出力>.part` に行い、成功時に rename します。
- User-Agent: 既定は `grabz/<バージョン>` です。`--user-agent` で変更できます。
- ヘッダーの優先順位: `-H` は `--user-agent`（既定値を含む）と `--referer` より優先します（curl と同じ）。ただし `-H` の `Range` は送りません。`Range` は grabz が分割取得などで必要なときだけ付けます。`-H` の `Host` はリクエストの Host として送り、別ホストへのリダイレクト先には送りません（curl と同じ）。
- `-H` の送り先: `-H` のヘッダーは、プレイリストが指す別ホストのセグメントや鍵を含め、すべてのリクエストに付きます。リダイレクト先にも付きますが、別ドメインへのリダイレクトでは `Authorization` や `Cookie` などを送りません。
- リトライ: `--retries`（既定 5）回まで、指数バックオフで再試行します。再試行の対象になる HTTP ステータスは `internal/httpx/httpx.go` の `retryableStatus` に定義しています。`Retry-After` も尊重します。
- 別音声: HLS に別ファイルの音声トラックがある場合、`--remux` なしでは `<名前>.<ext>`（映像）と `<名前>.audio.<ext>`（音声）の 2 ファイルを保存し、警告を出します。`--remux` ではひとつのファイルに結合します。`--audio-lang` で音声の言語を選べます。
- 画像に見せかけたセグメント: MPEG-TS のセグメントの先頭に画像（PNG、JPEG、GIF、BMP）が付いている場合は、画像部分を取り除き、MPEG-TS のパケットが始まる位置から書き出します。判定はセグメントの中身で行い、URL の拡張子や `Content-Type` は見ません。AES-128 で暗号化されたセグメントは、復号してから取り除きます。画像の後ろに MPEG-TS が見つからないセグメントと fMP4 のセグメントは、そのまま書き出します。
- remux: コンテナは `-o` の拡張子で決まり（`.mp4`、`.mkv`、`.mov`、`.ts` など）、`-o` がなければ `.mp4` です。`-o` に拡張子がないとエラーです。MP4/MOV では `-movflags +faststart` を付けます。直接ダウンロードにも使えます。`--remux` なしでは、出力の拡張子とストリームのコンテナが合わないとエラーになります。
- ライブ: ENDLIST が来るか、`--duration` に達するか、SIGINT（Ctrl-C）で止まります。いずれも録画済みの分を確定し（`--remux` なら remux も行い）、終了コード 0 で終了します。1 セグメントも録画しないうちに止まった場合は出力を作らず、SIGINT なら終了コード 130、`--duration` に達した場合は終了コード 1 のエラーです。開始時のプレイリストにセグメントがなければ、終了コード 2 のエラーです。ライブでは `-j` は無視され、トラックごとに 1 セグメントずつ取得します。
- ライブ中に録画が失敗した場合（プレイリストやセグメントの取得がリトライ上限まで失敗した、プレイリストを解析できない、非対応の暗号化に変わった、復号や書き込みに失敗したなど）、1 セグメント以上録画していればそこまでを確定して警告を出し、`done` イベントのあとに `error` を出して、その失敗の終了コード（HTTP なら 3、非対応の入力なら 4 など）で終了します。録画できたセグメントが 0 ならただのエラーです。
- VOD とサイズ既知の直接ダウンロードの SIGINT は、一時ファイルを削除して終了コード 130 です。
- サイズ不明の直接ダウンロード（インターネットラジオや HTTP の MPEG-TS など、終わりのないストリーム）の SIGINT は、ダウンロード済みの分を保存します。「サイズ不明」とは、最初の応答に `Content-Length` も `Content-Range` もない場合です。1 バイト以上受信していれば、`.part` を出力名に rename し（`--remux` なら remux も行い）、警告を出して終了コード 0 で終了します。受信が 0 バイトなら `.part` を削除し、終了コード 130 です。
- サイズ不明の直接ダウンロードの受信が途中で切断された場合や、`--timeout` を超えて止まった場合、1 バイト以上受信していれば、最初からやり直さずにそこまでを確定し（`--remux` なら remux も行い）、警告を出して、`done` イベントのあとに `error` を出し、終了コード 3 で終了します。受信が 0 バイトなら、これまでどおりリトライします。
- ライブ録画と、サイズ不明の直接ダウンロードの SIGINT・切断・タイムアウトで保存する分は、`--remux` の remux が失敗しても削除しません。生の `.part` ファイル（別音声があれば `.audio.part` も）を残し、警告でそのパスを示して終了コード 5 で終了します。
- 2 回目の SIGINT は、1 回目で始まった保存を打ち切ります。ライブ録画と、サイズ不明の直接ダウンロードの remux 中なら ffmpeg を止め、生の `.part` ファイル（別音声があれば `.audio.part` も）を残し、警告でそのパスを示して終了コード 130 で終了します。
- SIGTERM は SIGINT と同じに扱います。この README の SIGINT の記述は SIGTERM にも当てはまります。
- プロキシは標準の `HTTP_PROXY` / `HTTPS_PROXY` を使います。

## オプション一覧

`grabz --help` の出力です。

```
NAME:
   grabz - download a video from a URL (HLS or direct file)

USAGE:
   grabz [flags] <URL>

GLOBAL OPTIONS:
   --output string, -o string                                 output file path
   --force, -f                                                overwrite an existing output file
   --concurrency int, -j int                                  parallel connections (1-64) (default: 4)
   --type string                                              force the stream type: hls or direct
   --referer string                                           Referer header for all requests
   --header string, -H string [ --header string, -H string ]  extra request header "K: V" (repeatable)
   --user-agent string                                        User-Agent header (default: "grabz/<version>")
   --retries int                                              retries per request (default: 5)
   --timeout duration                                         dial, TLS, header and read-stall timeout (default: 30s)
   --remux                                                    remux the result with ffmpeg
   --ffmpeg string                                            path to ffmpeg [$GRABZ_FFMPEG]
   --quality string                                           HLS variant: best, worst or a max height (default: "best")
   --list                                                     list HLS variants and exit
   --audio-lang string                                        HLS audio rendition language
   --duration duration                                        maximum live recording time (without it, live recording runs until ENDLIST or SIGINT) (default: 0s)
   --progress string                                          progress output: auto, bar, json or none (default: "auto")
   --verbose, -v                                              debug logging
   --quiet, -q                                                errors only
   --version                                                  print version
   --help, -h                                                 show help

JSON OUTPUT (--progress json):
   stdout gets one NDJSON event per line; logs go to stderr. Every event has "type" and "time".
   start     url, kind (hls|direct), live, outputs, total_bytes, total_segments
   progress  downloaded_bytes, total_bytes, completed_segments, total_segments, speed_bps, eta_seconds
   warning   message
   remux     status (start|done)
   done      outputs, bytes, elapsed_seconds
   list      url, variants (with --list)
   error     code (usage|http|unsupported|remux|interrupted|internal), message
   A partial live or unknown-size recording can end with "done" followed by "error".

EXIT CODES:
   0    success (including SIGINT that saved a live or unknown-size recording)
   1    other error
   2    usage error (bad arguments, output already exists without --force)
   3    HTTP or network error after retries
   4    unsupported input (DRM, SAMPLE-AES, ...)
   5    ffmpeg / remux failure
   130  interrupted by SIGINT or SIGTERM
```

## 外部プログラムからの利用

`--progress json` を付けると、標準出力に 1 行 1 イベントの NDJSON を出します。ログは標準エラーに出ます。すべての行に `type` と `time`（RFC 3339）があり、不明な値は `null` です。`progress` は 500ms ごとと最後に出ます。

| type | 主なフィールド |
| --- | --- |
| `start` | `url`, `kind`（`hls` / `direct`）, `live`, `outputs`, `total_bytes`, `total_segments` |
| `progress` | `downloaded_bytes`, `total_bytes`, `completed_segments`, `total_segments`, `speed_bps`, `eta_seconds` |
| `warning` | `message` |
| `remux` | `status`（`start` / `done`） |
| `done` | `outputs`, `bytes`, `elapsed_seconds` |
| `list` | `url`, `variants`（`--list` のとき） |
| `error` | `code`, `message` |

`error.code` は `usage`、`http`、`unsupported`、`remux`、`interrupted`、`internal` のいずれかです。

実行例（`--progress json`）:

```json
{"type":"start","time":"2026-12-13T14:40:27+09:00","url":"http://127.0.0.1:8765/v.m3u8","kind":"hls","live":false,"outputs":["o.ts"],"total_bytes":null,"total_segments":2}
{"type":"progress","time":"2026-12-13T14:40:27+09:00","downloaded_bytes":8,"total_bytes":null,"completed_segments":2,"total_segments":2,"speed_bps":5389.62618226503,"eta_seconds":0}
{"type":"done","time":"2026-12-13T14:40:27+09:00","outputs":["o.ts"],"bytes":8,"elapsed_seconds":0.001514583}
```

`--list`:

```json
{"type":"list","time":"2026-12-13T14:40:27+09:00","url":"http://127.0.0.1:8765/m.m3u8","variants":[{"index":0,"url":"http://127.0.0.1:8765/v.m3u8","bandwidth":800000,"width":640,"height":360,"codecs":null,"frame_rate":null,"audio_group":null,"selected":true}]}
```

失敗時（出力先が既に存在する場合）:

```json
{"type":"error","time":"2026-12-13T14:40:27+09:00","code":"usage","message":"output file \"o.ts\" already exists (use --force to overwrite)"}
```

### 終了コード

| コード | 意味 |
| --- | --- |
| 0 | 成功（ライブ録画とサイズ不明の直接ダウンロードの SIGINT 終了を含む） |
| 1 | その他のエラー |
| 2 | 使い方の誤り（引数、既存ファイルなど） |
| 3 | HTTP・ネットワークエラー（リトライ上限） |
| 4 | 非対応の入力（DRM、SAMPLE-AES など） |
| 5 | ffmpeg / remux の失敗 |
| 130 | SIGINT・SIGTERM による中断（サイズ不明の直接ダウンロードは受信が 0 バイト、ライブは録画が 0 セグメントのときのみ。2 回目のシグナルで保存を打ち切ったときも） |

ライブ録画が途中で失敗した場合は、録画済みの分を保存したうえで、その失敗に応じた 1・3・4 などのコードで終了することがあります。サイズ不明の直接ダウンロードが途中で切断された場合やタイムアウトした場合も、受信済みの分を保存したうえで終了コード 3 で終了します。

## 開発

[mise](https://mise.jdx.dev/) でツールとタスクを管理しています。

| タスク | 内容 |
| --- | --- |
| `mise run build` | `dist/grabz` をビルド（静的、CGO 無効） |
| `mise run test` | `go test -race ./...` |
| `mise run lint` | golangci-lint |
| `mise run fmt` | フォーマット |
| `mise run check` | フォーマット確認、lint、テスト |
| `mise run release` | 対話形式でバージョンバンプを選択しタグ作成・push |
| `mise run release:snapshot` | GoReleaser のスナップショットビルド |
| `mise run tidy` | `go mod tidy` |

ffmpeg 依存のテストは ffmpeg がなければスキップされます。リリースは `v*` タグの push で GitHub Actions が GoReleaser を実行します。

## ライセンス

MIT。[LICENSE](LICENSE) を参照してください。
