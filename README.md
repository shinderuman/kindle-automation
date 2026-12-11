# kindle-automation

Amazon.co.jpの商品取得と、S3の既存データを使ったKindleチェックを行うGo CLIです。

```sh
go build -o kindle-automation ./cmd/kindle-automation
./kindle-automation product B08VW446VD
./kindle-automation search Cuvie
./kindle-automation search -scope books 篠浦知螺
```

`product` は商品1件、`search` はAmazonの検索結果の先頭ページをJSONで出力します。検索範囲は既定でKindleストアです。`-scope books` は本ストアで検索します。結果に含まれる版はASINごとに出力します。

価格とポイントがページに表示されない場合は `null`、形式を判定できない場合は `unknown` になります。取得エラーの詳細は標準エラーに出力し、終了コードは1です。

`product` でAmazonの年齢確認に回答すると、確認済みの匿名セッションをMacに保存し、以後の実行で再利用します。

## S3を使うチェック

`.env` に `AWS_PROFILE`、`AWS_REGION`、`S3_BUCKET`、`GITHUB_TOKEN` を設定します。商品通知には `SLACK_BOT_TOKEN`、`SLACK_NOTICE_CHANNEL`、`MASTODON_SERVER`、`MASTODON_ACCESS_TOKEN` を使います。`AMAZON_PARTNER_TAG` は任意です。

```sh
./kindle-automation check sale
./kindle-automation check new-release
./kindle-automation check paper-to-kindle
./kindle-automation gist new-release
```

| チェック | 保存と通知 |
| --- | --- |
| `sale` | `unprocessed_asins.json` の価格履歴を更新し、価格差・ポイント・還元率・クーポンまたは価格変動を通知する |
| `new-release` | 作者ごとにKindleストアと本ストアを検索して最新作を更新する。未通知の将来発売Kindleは `notified_asins.json` と `upcoming_asins.json`、条件を満たす紙書籍は `paper_books_asins.json` に保存する |
| `paper-to-kindle` | 紙書籍ページの版別リンクから同じJST発売日のKindle版を確認し、候補を保存する。紙書籍の元データはS3に保持する。変換を確認できた行は待機Gistと次回のAmazon取得対象から外し、紙書籍行の編集やKindle版の登録状態の変化があれば再確認する |

S3の閾値・除外語・Gist設定は `checker_configs.json` と `excluded_title_keywords.json` を参照します。既存のオブジェクトキー、JSONフィールド、手動編集を維持し、ETagで更新競合を検出します。セール追跡への追加は従来どおり手動です。発売日当日の通知は既存の `release-notifier` が担当します。
