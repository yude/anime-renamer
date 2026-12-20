# Jellyfin 用作品画像（ポスター・サムネイル）

作品フォルダごとに、Annict の情報から生成したタイトルポスターと、公式サイトのサムネイル画像を追加する機能です（既定では無効）。

## 使い方

```sh
# 整理済みライブラリ: 画像だけを後付けする対象と取得元をプレビュー → 実行
anime-renamer --artwork-only --dry-run --recursive /organized/
anime-renamer --artwork-only --recursive /organized/

# 新しい録画: リネーム・メタデータ付与と組み合わせて作品画像も追加
anime-renamer --group-by-work --metadata auto --artwork --recursive /recordings/

# 作品フォルダ 1 件あたりの制限時間を変更（既定 45s）
anime-renamer --artwork-only --artwork-timeout 90s --recursive /organized/

# 同梱日本語フォントの著作権表示とライセンスを確認
anime-renamer --artwork-font-license
```

`--artwork-only` は動画・NFO の書き換えや `ffmpeg` の実行を行いません。また、`--metadata-only`・`--metadata`（`none` 以外）・`--output` とは併用できません。

## 生成・取得する画像

| ファイル | 内容 |
| --- | --- |
| `poster.png` | Annict の作品名・放送年・放送期から生成する 1000×1500 の文字主体ポスター。同梱の BIZ UDPGothic フォントで描画するため、OS へのフォント導入や外部画像生成 API は不要（外部画像の合成も行わない）。フォントで描けない文字や収まらないタイトルは文字を削らず生成失敗として報告 |
| `thumb.jpg` / `thumb.png` / `thumb.webp` | 公式サイトの画像を無加工で保存したサムネイル |

## 対象判定と既存ファイルの保護

- **`--artwork-only` の作品 ID 参照元**:
  - 作品フォルダ内の `tvshow.nfo`（`<uniqueid type="annict">作品ID</uniqueid>`）または `.anime-renamer-artwork.json` を参照します。
  - Annict 上に同じ作品 ID が存在することを確認してから処理し、ID なし・削除済み作品はスキップします。フォルダ名での検索や別 DB への推測紐付けは行いません。エピソード NFO の Annict ID（エピソード ID）は作品 ID として使用しません。
- **`--artwork` の対象条件**:
  - 通常の厳密な照合で信頼度 90 以上になった作品のみを対象とし、全ファイルの処理後に作品単位で実行します。
  - 対象は作品名のフォルダ内にある録画のみです。既定（`renamed/` 配下への移動）では作品フォルダを作らないため、作品フォルダへ振り分けたい場合は `--group-by-work` を併用してください。
  - 同一フォルダに複数の Annict 作品 ID が混在する場合や、未整理の混在フォルダには画像を置きません。`duplicate/` 内の録画は親の作品フォルダとして扱います。
- **既存画像の保持**:
  - 作品フォルダ内にある既存の `poster` / `folder` / `cover` / `show` および `thumb` / `landscape` などの画像は、別名・別拡張子を含めて保持します。
  - 再実行しても既存画像を上書き・再取得せず、不足分のみを追加します。
- **記録ファイルとロック**:
  - 処理時に `.anime-renamer-artwork.json`（作品 ID・作品名・取得元を記録）を作成し、別作品の画像混入を防ぎます。
  - 作品フォルダ単位のファイルロックを使用し、作業用ファイルとロックは正常終了時に削除します。

## 公式サムネイルの取得ルールと安全性

- **取得優先順**: Annict の作品別 OGP URL を優先し、取得失敗時は推奨画像 URL を試します。URL 未登録の場合はポスターのみを生成し、サムネイルはスキップします。サムネイル取得に失敗しても、生成済みのポスターは保持したうえで失敗を報告します。
- **画像検証と制限**: 最大 **10 MiB**・**1600 万画素**、形式は **JPEG / PNG / WebP** に限定して検証後に保存します。
- **ネットワーク保護**: 画像ホストへ Annict の認証情報は送信しません。ローカル・プライベート IP アドレスへの接続は拒否します。
- **dry-run の動作**: `--dry-run` でも API 確認と画像の読み取り検証は行いますが、画像・`.anime-renamer-artwork.json`・ロックファイルは作成しません。

## 注意事項と Jellyfin への反映

- Annict に登録された画像 URL はリンク切れや続編間での共有があるため、`--dry-run` で取得元を確認することをおすすめします。
- 画像の取扱いは [Annict API 利用規約](https://annict.com/terms/api) を参照してください。
- Jellyfin への反映は対象作品のメタデータ更新で行います（CLI からスキャンや画像アップロードは実行しません）。
