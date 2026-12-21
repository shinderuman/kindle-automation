# kindle-automation 開発ルール

- 新刊チェックの作者検索はヘッドレスChrome、商品詳細はGoの `net/http` でAmazon.co.jpのHTMLを取得し、`goquery` で解析する。ASIN、ISBN、商品形式は独立して扱う。
- 既存S3キーとJSON契約を維持する。未知フィールドと手動編集を保持し、ETag付きの条件付き更新を行う。
- 商品通知はS3保存後に行う。失敗時はログに記録する。
- Goソースにコメントを追加しない。挙動は名前とテストで表す。
- テストでは外部サービスをスタブに差し替える。変更後はgofmt、go test、go vet、staticcheckを実行する。
