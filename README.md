# anime-renamer

[Annict](https://annict.com/) のデータをもとに、テレビ録画ファイルを自動整理・リネームする CLI ツールです。

```text
<出力先>/renamed/<作品名> #<話数> 「<サブタイトル>」.<元の拡張子>
```

既定では `renamed/` サブディレクトリ配下にリネームして移動します。`--group-by-work` を指定すると作品ごとのサブディレクトリ（`<出力先>/<作品名>/…`）に振り分けます。

対応拡張子: `.mp4` `.ts` `.m2ts` `.mkv` `.m4v`

## 主な機能

- **高精度な照合と安全なリネーム**: ファイル名から作品名・話数・サブタイトル・録画日を解析し、Annict API と照合。信頼度が閾値未満や話数を一意に特定できない録画はスキップ
- **話数がない録画の補完**: しょぼいカレンダーの放送履歴、`.ts`/`.m2ts` 内蔵の番組情報（EIT）、[EPGStation](https://github.com/l3tnun/EPGStation) の録画履歴を組み合わせて話数を特定
- **表記ゆれ・小数話対応**: 全角/半角や多様な話数表記（`ep.7` / `第7話` / `第七話` / `#7` 等）を吸収し、小数話（`#13.5` 等）も丸めず保持
- **Jellyfin 用メタデータ出力（任意）**: MP4/M4V/MKV への無劣化タグ埋め込み、または NFO ファイル生成に対応（`--metadata` / `--metadata-only`）
- **Jellyfin 用作品画像（任意）**: 作品フォルダへタイトルポスター（`poster.png`）と公式サムネイル（`thumb.*`）を追加（`--artwork` / `--artwork-only`）
- **プレビュー＆キャッシュ**: `--dry-run` での事前確認とローカルキャッシュによる API 呼び出し削減

## インストール

### Release から取得

[Releases](https://github.com/yude/anime-renamer/releases) から OS 向けのビルド済みバイナリ（Linux / macOS / Windows, amd64 / arm64）をダウンロードしてください。

### `go install` でインストール・更新

Go 1.26.5 以降が必要です。リリース前の変更も含める場合は `@master` を指定します（`@latest` は最新タグを優先します）。

```sh
go install github.com/yude/anime-renamer@master
```

配置先は `GOBIN`（未設定時は `$(go env GOPATH)/bin`）です。`/usr/local/bin` に置く場合は `GOBIN=/usr/local/bin` を指定してください。

### ソースからビルド

```sh
git clone https://github.com/yude/anime-renamer.git
cd anime-renamer
go build -o anime-renamer .
```

## クイックスタート

### 1. Annict アクセストークンの設定

Annict の[アクセストークン](https://annict.com/settings/apps)を環境変数 `ANNICT_ACCESS_TOKEN`、または対象ディレクトリ（もしくは親ディレクトリ）の `.env` に設定します。

```sh
export ANNICT_ACCESS_TOKEN=xxxxxxxxxxxxxxxx
```

### 2. リネームを実行

まずは `--dry-run` で結果を確認してから実行します。

```sh
# 1ファイルをプレビュー
anime-renamer --dry-run "花ざかりの君たちへ 第2期 ep．7「ずっとそばにいたいから」 (20260813).mp4"

# ディレクトリを再帰的にプレビュー → 実行
anime-renamer --dry-run --recursive /recordings/
anime-renamer --recursive /recordings/
```

### 3. メタデータ・作品画像の付与（任意）

```sh
# 作品フォルダへ振り分け＋メタデータ付与＋作品画像追加をまとめて実行
anime-renamer --group-by-work --metadata auto --artwork --recursive /recordings/

# リネーム済みライブラリにメタデータだけを後付け
anime-renamer --metadata-only --recursive /organized/

# 整理済みライブラリに作品画像だけを後付け
anime-renamer --artwork-only --recursive /organized/
```

## オプション

```text
anime-renamer [options] <file|directory>
```

### 基本

| オプション | 既定値 | 説明 |
| --- | --- | --- |
| `--dry-run` | `false` | ファイルを変更せずプレビューのみ表示 |
| `--recursive` | `false` | サブディレクトリも再帰的に処理 |
| `--output` | 入力と同じ場所 | 出力先ディレクトリ（`--metadata-only` / `--artwork-only` と併用不可） |
| `--group-by-work` | `false` | 作品ごとのサブディレクトリ（`<出力先>/<作品名>/`）を作成して振り分け（既定は `<出力先>/renamed/` 配下へ移動。`--metadata-only` / `--artwork-only` と併用不可） |
| `--verbose` | `false` | Annict の詳細情報や補完ログを表示 |
| `--no-cache` | `false` | ローカルキャッシュ（`~/.cache/anime-renamer`）を使用しない |

### 照合・補完

| オプション | 既定値 | 説明 |
| --- | --- | --- |
| `--confidence` | `90` | 自動リネームに必要な最低信頼度（`0`〜`100`） |
| `--ts-metadata` | `true` | `.ts`/`.m2ts` の内蔵番組情報（EIT）を照合に使用（`--ts-metadata=false` で無効化） |
| `--epgstation-url` | なし | 日付のみ録画の補完に使う EPGStation の URL（`EPGSTATION_URL` または `.env` でも指定可） |

### Jellyfin メタデータ

| オプション | 既定値 | 説明 |
| --- | --- | --- |
| `--metadata` | `none` | 出力方式: `none` / `auto`（MP4・M4V・MKV は埋め込み、TS・M2TS は NFO） / `embedded` / `nfo` |
| `--metadata-only` | `false` | 動画名・配置を変えずメタデータのみ付与（`--metadata` 省略時は `auto`） |
| `--metadata-season` | `1` | Annict 作品ごとのローカルシーズン番号（タイトルから推測しない） |
| `--keep-backup` | `false` | 埋め込み成功後も復旧用バックアップを保持 |
| `--metadata-timeout` | `30m` | 動画 1 本あたりの埋め込み・検証の制限時間 |

### Jellyfin 作品画像

| オプション | 既定値 | 説明 |
| --- | --- | --- |
| `--artwork` | `false` | 照合済みの作品フォルダにポスター・サムネイルを追加（作品フォルダ外の録画は対象外のため、通常は `--group-by-work` と併用） |
| `--artwork-only` | `false` | 既存の Annict 作品 ID を使って画像のみ後付け（動画・NFO は変更しない） |
| `--artwork-timeout` | `45s` | 作品フォルダ 1 件あたりの画像処理の制限時間 |
| `--artwork-font-license` | `false` | 同梱日本語フォントの著作権表示とライセンスを表示 |

## 詳細ドキュメント

各機能の仕様・前提条件・安全機構の詳細は `docs/` 配下にまとめています。

| ドキュメント | 内容 |
| --- | --- |
| [照合・補完と命名ルール](docs/matching.md) | 出力パス規則、信頼度、小数話・スキップ条件、しょぼいカレンダー／TS 番組情報／EPGStation 補完、個別対応一覧 |
| [Jellyfin 用メタデータ](docs/metadata.md) | タグ埋め込みと NFO の使い分け、無劣化検証、バックアップと復旧、既存 NFO の保護、Jellyfin 側の設定 |
| [Jellyfin 用作品画像](docs/artwork.md) | ポスター生成・公式サムネイル取得の仕組み、作品 ID の参照元、既存画像の保護と制約 |

## 開発

```sh
go build ./...
go vet ./...
go test ./...
```

GitHub Release を公開すると、GitHub Actions が各 OS 向けバイナリを自動ビルドして添付します。

## License

[MIT](LICENSE)
