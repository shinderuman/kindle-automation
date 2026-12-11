# kindle-automation

Amazon.co.jpの商品取得と、S3データを使ったKindleチェックを行うGo CLIです。

```sh
go build -o kindle-automation ./cmd/kindle-automation
./kindle-automation product B08VW446VD
./kindle-automation search Cuvie
./kindle-automation search -scope books Cuvie
```

## S3を使うチェック

`.env` に `AWS_PROFILE`、`AWS_REGION`、`S3_BUCKET`、`GITHUB_TOKEN` を設定します。商品通知には `SLACK_BOT_TOKEN`、`SLACK_NOTICE_CHANNEL`、`MASTODON_SERVER`、`MASTODON_ACCESS_TOKEN` を使います。`AMAZON_PARTNER_TAG` は任意です。

```sh
./kindle-automation check sale
./kindle-automation check new-release
./kindle-automation check paper-to-kindle
./kindle-automation gist new-release
```

チェックの設定はS3の `checker_configs.json` と `excluded_title_keywords.json` にあります。
