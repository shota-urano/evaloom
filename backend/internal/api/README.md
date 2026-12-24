# API 共通基盤

仕様の正本は `docs/specs/01-architecture.md` 5.3 と
`docs/specs/02-data-model.md` 3.1。以下は仕様に記載がない部分の実装判断。

- 一覧の応答は `{"items": [], "nextCursor": ""}`。終端の cursor は空文字列。
- limit は 1〜200 の十進整数。省略時は50。空文字、重複指定、不正値、範囲外は400。
  上限を超えた値を200へ丸めない。
- cursor は `resource + "\n" + lastID` の padding なし base64url。
  別の一覧の cursor、不正な形式、cursor の重複指定は400。空文字は先頭ページ。
- 並び順は ID の昇順（SQLite の BINARY 順）。cursor の ID より後を取得する。
  その ID の行が削除されても継続できる。limit の変更は許可する。
  一覧全体のスナップショットは保持しない。
- エラーの `details` は常に配列。詳細がない場合は空配列。
  共通の入力検証では `required`、`invalid_format`、`invalid_json`、
  `invalid`、`out_of_range` を reason に使う。
- JSON 入力はオブジェクト1個だけを受け付け、未知のフィールドを拒否する。
  必須項目などの業務上の検証はハンドラ側で追加する。
- ULID は大文字の26桁。slug は小文字英数字をハイフンで連結した形式。
  task ID の連番は数字列とし、桁数を固定しない。ID の長さ上限は追加しない。
- 時刻は UTC を受け付け、`+00:00` を `Z` に統一して返す。
  秒未満の精度がある場合は保持する。

実エンドポイントは `GET /api/runners`（01 の5.1、05 の5節、13 の3章）。
既存の runners テーブルだけで読み取りを実現でき、登録処理を追加する必要がないため選んだ。
返却項目は `id`、`name`、`status`、`lastHeartbeatAt`、`createdAt`。
登録直後でheartbeatを受信していない場合、`lastHeartbeatAt` は `null`。
トークンのハッシュとローカルパスは返さない。Runner ID は文字列として保持し、
02 の runners の例 `mac-mini` にない制約をこの一覧で加えない。

本人用APIの認証は `18-remote-access.md` 3.3〜3.6 に基づく。
`NewHandler` は `OwnerAuth` を必須で受け取る。
以下は仕様にない部分の実装判断。

- ログインは `POST /auth/login` で ID とパスワードを照合する。
  一回限りのログイン URL は生成せず、起動時の出力やログにも出さない。
  `GET /auth/login` は token の有無にかかわらず404を返し、Cookieを発行しない。
- Cookie名は `evaloom_session`。属性とセッションの保存・有効期限は
  下の「IDとパスワードによるログイン」を参照する。
- 認証済みの `GET /api/session` からCSRFトークンを再取得できる。
  ログイン応答を含め、応答に `Cache-Control: no-store` と
  `Referrer-Policy: no-referrer` を付ける。
- Hostは実際の待ち受け先、Originは `http://127.0.0.1:<実ポート>` と完全一致させる。
  `-remote-host <名前>` か `-remote-host <名前>:<ポート>` を指定したときは、そのHostと `https://<指定した値>` の組も許可する
  （18の3.2、Q88）。指定が無ければループバックだけを許可する。
  名前はスキーム・ワイルドカードを含まないDNS名を1つ指定する。ポートは1〜65535の10進（先頭の0なし）で、
  443は指定できない。ブラウザがHostとOriginから443を省くためである。
  Forwarded系ヘッダは参照しない。Origin省略はGET・HEAD・OPTIONSだけ許可する。
  同一オリジンの読み取りで省略されうるためである。
  空・null・複数Origin、別スキーム、別ポートは拒否する。
- 本人用の検証順はHost、Origin、Authorizationの区分、Cookie、CSRF。
  CookieとCSRFトークンの重複は拒否する。
  GET・HEAD・OPTIONS以外は未知のメソッドもCSRF検証の対象とする。
- 拒否記録は `actor=system`、`action=auth.reject`、`target_type=request`、
  `target_id=要求パス`。detailはmethod・reason・code・statusを保持する。
  reasonは `host_mismatch`、`origin_mismatch`、`invalid_session`、
  `invalid_csrf`、`invalid_login`、`invalid_runner_token`、`wrong_auth_class`、
  `runner_mismatch`。未認証の主体をownerとは記録しない。
  クエリ、Cookie、各トークン、要求本文、ヘッダの生値は保存しない。
  記録に失敗した場合は共通形式の500を返し、後続処理を実行しない。

IDとパスワードによるログインとセッションは `18-remote-access.md` 3.4・3.5・3.8 に基づく。
以下は仕様にない部分の実装判断。

- `POST /auth/login` の本文は `{"id","password"}` だけを受け付ける（未知のフィールドは400）。
  本文は64KiBまで。Host・Originの照合は他の書き込みと同じで、CSRFトークンは要らない。
  成功時は200で `{"csrfToken":"..."}` を返し、Cookieを設定する。
- IDの違いとパスワードの違いは同じ401・同じ本文
  （`unauthenticated`、`ID or password is incorrect`、details空）で返す。
  IDが違ってもargon2idの照合を必ず行い、応答時間でIDの正否が分からないようにする。
- パスワードが未設定のときは401で、detailsに
  `{"field":"owner_credentials","reason":"not_set"}` を入れ、
  メッセージで `evaloomd owner set-password` の実行を案内する。
  仕様（6章）は状態コードを決めていないため、ログイン画面が設定手順を出せる形を選んだ。
- セッションの値は32バイトの乱数をpaddingなしbase64urlにしたもの。
  DBにはSHA-256の小文字hexだけを保存する。
- CSRFトークンは、セッションの値を鍵にした `HMAC-SHA256("evaloom owner csrf v1")` の
  paddingなしbase64url。DBには `csrf_token_hash` としてそのSHA-256だけを保存する。
  `GET /api/session` はCookieの値から同じトークンを計算して返すので、
  DBに平文を置かずに今の形（セッションごとのトークンの再取得）を保てる。
- 有効期限は作成時刻（秒単位に切り捨て）から72時間。使っても延ばさない（Q92の案）。
  Cookieの `Max-Age` は259200秒。`via` が `tailnet` のときだけ `Secure` を付ける。
  受信したHostが設定したTailscale名と一致するときは `via=tailnet`、
  待ち受け先と一致するときは `via=loopback` とする。TLSはTailscaleが終端するため、
  `r.TLS` や転送ヘッダ、送信元アドレスでは判定しない。
- 期限切れの行は、新しいセッションを作るときに同じトランザクションで消す。
  期限切れの判定は照合のたびに行うため、行が残っていても使えない。
- 監査記録: 成功は `actor=owner`、`action=auth.login`、`target_type=owner_sessions`、
  `target_id=セッションのULID`、detailは `method`・`via`。
  失敗は `actor=system`、`action=auth.login_failure`、`target_type=request`、
  `target_id=/auth/login`、detailは `method`・`reason`
  （`invalid_credentials`・`password_not_set`・`invalid_request`）・`via`・`code`・`status`。
  送られたIDとパスワードは記録しない（パスワードをID欄に入れ間違える場合があるため）。
  成功の記録はセッションの保存と同じトランザクションで行い、どちらかが失敗したら
  Cookieを返さず500にする。失敗の記録に失敗したときも500にする。
- テストと `make demo` は起動前に CLI で一時 DB のパスワードを設定する。
  `make demo` は管理画面の URL と、一時 DB 専用のテスト用 ID・パスワードを表示する。

Runner用の認証は `01-architecture.md` 3.4のQ3案と5.2、6節、
保存先は `02-data-model.md` 3.2の `runners` に基づく。
以下は仕様にない部分の実装判断。

- 登録は `evaloomd -db <DBパス> runner register -worktree-root <絶対パス>
  [-name <表示名>] <Runner ID>`。Goのflag規約に合わせ、フラグはIDより前に置く。
  表示名を省略するとIDを使う。サーバーを起動せずDBを初期化して登録し、
  トークンだけを1行で出力する。通常の `evaloomd` 起動時には再表示しない。
- Runner IDは空文字、`.`、`..`、スラッシュ、バックスラッシュ、空白、制御文字、
  不正UTF-8を拒否する。APIの単一パス要素として扱える最小限の制約とし、
  ULIDやslugには限定しない。表示名は非空のUTF-8で制御文字を含まないこと。
  worktree rootは絶対パスを必須とし、正規化して保存する。
  ディレクトリの作成、存在や権限の検証はこのコマンドでは行わない。
- トークンは32バイトの暗号学的乱数をpaddingなしbase64urlで表す。
  DBにはトークン文字列のSHA-256を小文字hexで保存する。
  十分な乱数を持つトークンなので、パスワード用の低速ハッシュは使わない。
  登録の書き込みが成功した後に一度だけ表示し、重複IDはエラーとする。
  既存行のトークンを上書きせず、失敗時はトークンを表示しない。
  表示先への書き込みに失敗した場合はエラーを返すが、登録済みの行は残る。
  トークンの復元・ローテーション・削除用コマンドは追加しない。
- 登録時は `status=offline`。既存のNOT NULL制約に合わせ、未受信の
  `last_heartbeat_at` は空文字を保存し、一覧では `null` を返す。
  未受信以外の時刻は従来どおりUTCのRFC 3339で扱う。
- Runnerは単一の `Authorization: Bearer <token>` で認証する。
  Bearerの大文字小文字は区別しない。複数ヘッダや余分な要素、非正規の
  base64url表記、未知のトークンは401。要求ごとにDBのハッシュでIDを解決し、
  キャッシュしない。同じハッシュが複数のRunnerを指す場合は500で拒否する。
- Runnerからの要求はOriginとCSRFを必須にしない。Hostの一致と、指定された
  Originの一致は検証する。本人用のOrigin・CSRF検証は従来のまま維持する。
- 本人用APIで有効なRunnerトークンを検出した場合は403。
  Runner用APIで有効な本人セッションを検出した場合も403。
  両方の認証情報を送った場合も403とし、一方の認証を他方へ流用しない。
  本人用APIへの不正なAuthorizationは、本人のCookieがあっても401。
  拒否は従来と同じ `auth.reject` の監査記録を残す。
- 最小のRunner用エンドポイントに `POST /api/runners/{id}/claim` を選んだ。
  Runner IDの一致まで確認でき、heartbeatやExecutionの状態を変更する必要が
  ないためである。認証成功後も割り当ては行わず、共通形式の422
  `precondition_failed`（`Runner claim is not available`）を返す。
  仕事の割り当て自体はTaskの後続実装に委ねる。
- 01の5.2にある残りのPOSTパスもRunner用認証に予約する。
  認証成功後は共通形式の404を返し、業務処理は追加しない。
  同じパスのGETは本人用認証を通るため、SSEのGETとRunner報告のPOSTを
  区別できる。Execution報告の業務処理を追加するときは、認証したRunnerの
  IDを使ってExecutionの所有権を副作用の直前にも検証すること。

SSE配信は `01-architecture.md` 5.1・5.4、保存先とイベント種別は
`02-data-model.md` 3.2の `execution_events` と5.3に基づく。
`GET /api/executions/{id}/events` を既存の本人用認証で保護する。
基盤実装時点の発行経路はControl Plane内部の `store.AppendExecutionEvent` のみとした。
実在するExecutionのイベントを永続化でき、業務イベントの発生元やRunnerの
Execution所有権検証を今回追加する必要がないためである。
関数はDBとトランザクションの両方を受け付ける。呼び出し元が機密情報を除外し、
状態変更と同じトランザクションで保存した場合はcommit後に配信する。
現在は同じパスのRunner用POSTでログも受け付ける。要求形式、再送時の重複排除、
Artifact登録は`backend/launchd/README.md`の「Runnerのログ収集と再送」を参照する。

以下は仕様に記載がない部分の実装判断。

- SSEの `id` はDBが採番した整数の十進文字列、`event` は保存済みの種別、
  `data` は保存済みpayloadのJSON。JSON内の改行を安全に送るため1行に圧縮する。
- ヘッダ省略時は保存済みの先頭から配信する。指定時はそのIDを含めず後続を
  ID昇順に送る。他のExecutionのイベントは配信しない。
- `Last-Event-ID` は正のint64の十進表記を1個だけ受け付ける。
  空文字、0、符号、先頭の0、重複、非整数、範囲超過は400 `validation_failed`。
  対象Executionが無ければ404。IDの行が未保存・削除済み・別Executionの場合は
  422 `precondition_failed` とし、先頭への巻き戻しや最新位置への丸めは行わない。
  保持期間・削除処理は仕様02のスコープ外なので追加しない。
- SQLiteを250ミリ秒ごとに読み、1回200件のバッチで取得する。
  全件の履歴や接続ごとのイベントキューをメモリに保持しない。
  バッチが満杯なら待たずに次を読み、履歴の再送から新着の配信まで同じ
  `id > 最後に送ったID` の条件を使う。commit通知との取りこぼし競合を避け、
  既存のトランザクションからの保存にも対応するためポーリングを選んだ。
- 接続時はイベントがなくてもヘッダをflushする。GETにCSRFトークンは不要。
  HEADは同じ検証後にヘッダだけを返し、接続を保持しない。
  既存認証の `Cache-Control: no-store` を維持する。独自のheartbeatやretry値は
  追加しない。初回のDBエラーは共通形式の500、配信開始後のDBエラーはログに
  記録して接続を終了する。HTTP切断やdaemon終了時は読み取りを停止する。

タスク詳細は `GET /api/tasks/{id}` で返す。応答本文の構造は仕様に記載が
ないため、既存の Tasks 一覧と同じタスク項目、`projectId`、
`latestExecution` に `executions` 配列を追加する。
`executions` はページ分割せずに seq 昇順で返し、各要素は `id`、`seq`、
`mode`、`status`、`errorClass`、`profileVersion`、`profileCommitSha`、
`startedAt`、`finishedAt` を持つ。Profile の版と SHA は現在の割り当てではなく、
Execution に固定した値を返す。未固定の Profile、未記録の開始・終了時刻、
エラー分類は `null`、Execution がない場合は空配列と
`latestExecution: null` を返す。開始・終了時刻は UTC の RFC 3339 とし、
秒未満の精度を保持する。タスクと履歴は1つの SELECT で読み取る。

Execution詳細は `GET /api/executions/{id}` で返す。応答本文の構造は仕様に
記載がないため、タスク詳細のExecutionと同じ項目に `taskId`、`runnerId`、
`role`、`harnessId`、`profileId`、`contextRevisions` を追加する。
未固定・未記録の値は `null`、記録のない一覧は空配列で返す。

`contextRevisions` は `id`、`layer`、`kind`、`sourcePath`、`sourceCommitSha`、
`contentHash` を持つ。仕様13の3.3に従い、本文の `content` は含めない。
既存のContext読み出しに合わせ、global、harness、project、taskの順に並べ、
同じ階層ではパス、IDの昇順とする。Executionと一覧は同じトランザクションで
読み取る。

PR URL、Gate結果、worktree、Block（Gate・Context・Git の停止）は
software-engineer へ移したため返さない（`docs/specs/19-routing-and-stages.md` 3.11）。

`POST /api/executions/{id}/context` はRunnerのBearer認証を使い、そのExecutionを
担当するRunnerだけが呼べる。既存のProfile固定版の読み出し結果を受け取り、
Harnessのパス・版・ハッシュとTaskの内容・ハッシュを保存する。Globalの保存は
`GlobalContextSource` が返した選択済みファイルを使い、内容からSHA-256を計算する。
保存と `context_pinned` の発行は同じトランザクションで行う。再呼び出しでは
Globalの取得を行わず、保存済みの行から同じExecution Contextを返す。

Globalの選択と読み取り元の設定はContext Builder側の責務として残している。
`NewHandlerWithContextSource` で取得元を渡せる。既存のコンストラクタとevaloomdは
まだ取得元を渡さないため、Globalの行を追加しない。仕様07・02にはGlobalの
`source_revision` の決め方とデプロイ時の読み取り元の設定方法がないため、
この実装では決めず、取得元が相対パス・版・内容を返す境界を設けた。
Taskの `source_revision` も仕様には定義がなく、既存のExecution IDを使う処理を
維持している。これらの確定には仕様の補足が必要となる。

Reportedは準備の段の結果の保存処理を再利用する。context APIの入力には含めず、
渡す文脈と `revisionIds` にも含めない。`layer=project` はAPIから指定できず、
DBの既存CHECK制約でも拒否する。記録の選択・整形・矛盾検出は今回変更していない。

`GET /api/executions/{id}/records/{artifactId}`（仕様07 5章、Q208）はRunnerの
Bearer認証を使い、そのExecutionを担当するRunnerだけが呼べる。そのExecutionに
固定した記録（layer=harness・kind=record）を、Executionと同じスペシャル
ハーネスの harness_records を通してだけ引き、成果物のファイルを返す。固定した
一覧に無い artifactId は404を返す。固定した記録のファイルが成果物ストアに
無いときも404を返し、Runnerはその記録を `records/` に置かずに段のログへ残して
作業を続ける。仕様はファイルが無いときの応答コードを決めていないため、Runnerが
「無い」と判断できる404を使った。
