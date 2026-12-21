# kindle-automation

Amazon.co.jpとS3のデータを使って、Kindleのセール・新刊・紙書籍の電子化を確認するGo CLIです。

```sh
go build -o kindle-automation ./cmd/kindle-automation
```

`.env` に `AWS_PROFILE`、`AWS_REGION`、`S3_BUCKET`、`GITHUB_TOKEN` を設定します。商品通知には `SLACK_BOT_TOKEN`、`SLACK_NOTICE_CHANNEL`、`MASTODON_SERVER`、`MASTODON_ACCESS_TOKEN` を使います。`AMAZON_PARTNER_TAG` は任意です。

```sh
./kindle-automation check sale
./kindle-automation check new-release
./kindle-automation check paper-to-kindle
```

チェックの設定はS3の `checker_configs.json` と `excluded_title_keywords.json` にあります。

新刊チェックの作者検索にはGoogle Chromeが必要です。
