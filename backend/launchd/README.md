# launchdユーザーエージェント

`01-architecture.md`の3.1、3.2、4節に基づく、独立した2つの常駐プロセスのplistテンプレート。
`RunAtLoad`でロード時に起動し、`KeepAlive`で終了後に再起動する。
シェルや`go run`を経由せず、ビルド済みバイナリを直接起動する。

`__EVALOOM_ROOT__`はlaunchdが展開する変数ではない。利用前にリポジトリの絶対パスへ置換する。

## 本番のデータの置き場所（2026-11-22 本人決定）

Mac mini で常駐させる本番の Evaloom のデータ（DB、成果物、Runner の設定・トークン・ログイン情報、作業領域、ログ、ビルドしたバイナリ、管理画面のビルド）は、リポジトリの外の`~/evaloom-data/`に置く。
以下の手順は`data/`を例にしているが、本番では`data/`を`~/evaloom-data/`に読み替える。管理画面は`-web ~/evaloom-data/web`のように、リポジトリの`frontend/dist`ではなく写しを指す。

リポジトリの`data/`に本番の DB を置くと、Runner の heartbeat が5秒ごとに DB を書き換え、`make verify`の demo テスト（追跡ファイルと普段の DB が変わらないことを確かめる）が落ちる。開発のビルドで本番の管理画面が変わることも避けるため、本番と開発の置き場所を分けた。

## ビルドとplist生成

リポジトリのルートから実行する。生成物はGit管理外の`data/`内に置く。
同名の生成済みplistがある場合、以下の処理は上書きせず失敗する。

```sh
mkdir -p data/bin data/logs data/launchd
(cd frontend && npm ci && npm run build)
(cd backend && go build -o ../data/bin/evaloomd ./cmd/evaloomd)
(cd backend && go build -o ../data/bin/evaloom-runner ./cmd/evaloom-runner)
python3 - <<'PY'
from pathlib import Path
import plistlib

root = Path.cwd().resolve()
for template in sorted((root / "backend/launchd").glob("*.plist")):
    with template.open("rb") as source:
        config = plistlib.load(source)
    config["ProgramArguments"] = [
        value.replace("__EVALOOM_ROOT__", str(root))
        for value in config["ProgramArguments"]
    ]
    for key in ("WorkingDirectory", "StandardOutPath", "StandardErrorPath"):
        config[key] = config[key].replace("__EVALOOM_ROOT__", str(root))
    with (root / "data/launchd" / template.name).open("xb") as target:
        plistlib.dump(config, target)
PY
plutil -lint data/launchd/*.plist
```

launchdはDBとログの親ディレクトリを作成しないため、`data/`と`data/logs/`を事前に用意する。
`evaloomd`はマイグレーションが成功してからHTTP待ち受けを開始する。
DB初期化やポートの確保に失敗した場合は、標準エラーへ理由を出して終了コード1で終了する。
両プロセスともSIGINTとSIGTERMで終了する。

## 本人のパスワード設定

起動前に、管理DBと同じパスを指定してIDとパスワードを設定する。
パスワードは表示せず標準入力から2回読み、一致した場合だけ保存する。

```sh
data/bin/evaloomd -db data/evaloom.db owner set-password -id <本人のID>
```

管理画面は `http://127.0.0.1:8080/` を開く。
起動ログにはログインURLを出力しない。再設定も同じコマンドを使い、既存のセッションはすべて無効になる。

## プログラム用の鍵（仕様 20）

外のプログラム（brain-harness の起動・取り込みプログラムなど）が仕事を頼み、結果を取り出すための鍵。
鍵1つに振り分け先を1つだけ登録する。発行は本人が Mac mini のターミナルで行い、鍵の値は標準エラーに1回だけ出る（`runner register` と同じ。DB にはハッシュだけが残る）。

```sh
# 鍵を画面に出さずにファイルへ置く例。失敗したときはファイルにエラーの文が入るので、中身が43文字の1行かを確かめる。
mkdir -p "$HOME/Library/Application Support/brain-harness"
(umask 077; data/bin/evaloomd -db data/evaloom.db client register -harness researcher -name "brain-harness research" brain-research \
  2> "$HOME/Library/Application Support/brain-harness/evaloom-intake-key")
data/bin/evaloomd -db data/evaloom.db client list
data/bin/evaloomd -db data/evaloom.db client revoke brain-research
```

出た鍵は、使うプログラムだけが読むファイルに本人が置く（例: `~/Library/Application Support/brain-harness/evaloom-intake-key`、権限 0600）。リポジトリ・ログ・会話には書かない。
発行は、移行 0034 を含む版の `evaloomd` に入れ替えて起動した後に行う。古い版の `evaloomd` が動いている DB に新しい版の CLI で発行すると、動いている古い版の知らない移行が DB に当たるため。
入口は `http://127.0.0.1:<port>/api/programs/tasks`。`tailscale serve` の名前からは受け付けない。

## 待ち受けの確認

`evaloomd`の起動ログに実際の待ち受けアドレスを出力する。
実行中のプロセスのPIDを指定して確認する。

```sh
lsof -nP -a -p <evaloomdのPID> -iTCP -sTCP:LISTEN
```

表示されるTCPリスナーは`127.0.0.1:8080`の1本だけとする。
ホストはコード内でIPv4の`127.0.0.1`に固定し、ホストを変更するフラグは設けない。
Runnerは待ち受けソケットを作らず、管理DBにもアクセスしない。

## 実装時に決めた値と範囲

- 既定ポートは8080。変更する場合は`evaloomd -port <番号>`またはplistの`-port`引数を指定する。`-port 0`はOSが空きポートを割り当てる検証用。
- HTTPヘッダー受信の上限は5秒。SIGTERM等を受けた後のHTTP終了待機も5秒とし、超過した場合は接続を閉じてエラー終了する。
- launchdのラベルは`org.evaloom.evaloomd`と`org.evaloom.evaloom-runner`。バイナリ、DB、ログの配置例は`data/`配下とする。これらは仕様で固定された名称やパスではない。
- 管理画面は`frontend`のビルド成果物（`frontend/dist`）を`evaloomd -web <ディレクトリ>`で同一オリジン配信する。`-web`を省略すると管理画面は配信しない。指定したディレクトリに`index.html`が無い場合は起動時にエラー終了する。`/api/`と`/auth/`以外で拡張子の無いパスは`index.html`を返す（画面側のルーティング用）。
- Global Context（`docs/specs/07-context.md` 3.5、Q206・Q207）は`evaloomd -evaloom-repo <evaloomリポジトリの絶対パス>`で指定する。フラグ名は仕様で固定されたものではない。evaloomdは起動時にそのリポジトリのHEADのcommit SHAを1回だけ読み、以後の`context/global/`の読み出しはそのcommitから行う。作業ツリー・インデックスの未コミットの変更や、起動後のcommitは使わない。commitを変えたら再起動する。パスはリポジトリのルートの絶対パスとし、Gitリポジトリでない・サブディレクトリ・commitが無い場合は起動時にエラー終了する。`context/global/`が無いか空なら、globalの行を作らずに作業の段へ進む。`-evaloom-repo`を省略するとGlobal Contextは渡さない（globalの行を作らない）。plistは`__EVALOOM_ROOT__`を指定する。
- Runnerは`-config <JSONファイル>`を読み、起動直後からheartbeatとclaimのpullループを動かす。設定例と通信時の動作は「Runnerの設定と起動時heartbeat」を参照する。plistは`data/runner.json`を指定するため、登録前に設定ファイルとトークンファイルを用意する。

## 製品用Sandboxイメージとプロキシのビルド

仕様の正本は`docs/specs/05-runner.md`の4.1と`docs/specs/09-sandbox.md`。
製品用Dockerfileは`backend/containers/`に置く。
作業用イメージはEvaloom全体で共通の1つとし、Codex、Claude Code、Git、Python 3を含む。
workとProposal Sandboxは常にこのイメージを使う。
prepare・check・publishも、Profileで別のruntimeを宣言しなければ同じイメージを使う。
テスト専用の`backend/internal/securitytest/Dockerfile.*`とは分けて管理する。

Dockerサーバを起動してから、以下をリポジトリのルートで実行する。
CLIの版は両方を明示する。どちらかが未指定または空なら、パッケージの取得前にビルドが失敗する。
以下の版とイメージ名はビルド例であり、Runnerの暗黙の既定値にはしない。

```sh
set -eu
sandbox_runtime=$(command -v docker)
sandbox_arch=$("$sandbox_runtime" version --format '{{.Server.Arch}}')
test -n "$sandbox_arch"
"$sandbox_runtime" build --platform "linux/$sandbox_arch" \
  -f backend/containers/Dockerfile.work \
  --build-arg CODEX_VERSION=0.163.0 \
  --build-arg CLAUDE_VERSION=2.1.316 \
  -t evaloom-harness:local backend/containers
"$sandbox_runtime" build --platform "linux/$sandbox_arch" \
  -f backend/containers/Dockerfile.proxy \
  -t evaloom-proxy:local backend/containers

# macOSホストのCPUではなく、上で取得したDockerサーバのCPU種別に合わせる。
# 既存バイナリを上書きしないよう、新しいディレクトリへ出力する。
mkdir -p data/bin
sandbox_build_dir=$(mktemp -d "$PWD/data/bin/sandbox.XXXXXX")
(cd backend && GOOS=linux GOARCH="$sandbox_arch" CGO_ENABLED=0 \
  go build -o "$sandbox_build_dir/evaloom-sandbox-proxy-linux" ./cmd/evaloom-sandbox-proxy)

# data/runner.jsonへ組み込むcontainer欄を表示する。ファイルは作成しない。
python3 - "$sandbox_runtime" "$sandbox_build_dir/evaloom-sandbox-proxy-linux" <<'PY'
import json
from pathlib import Path
import sys

print(json.dumps({"container": {
    "runtimePath": str(Path(sys.argv[1]).resolve()),
    "image": "evaloom-harness:local",
    "proxyImage": "evaloom-proxy:local",
    "proxyBinary": str(Path(sys.argv[2]).resolve()),
    "cpus": 4,
    "memoryMiB": 8192,
}}, indent=2))
PY
```

表示された`container`欄を、次節のほかの必須項目と合わせて`data/runner.json`に指定する。
`runtimePath`はDocker CLI、`proxyBinary`は上でビルドしたLinux用バイナリの絶対パスである。
プロキシのイメージには`/usr/bin/env`、`/bin/busybox`、CA証明書を含む。
Runnerが`proxyBinary`を読み取り専用でマウントして起動するため、プロキシ本体はイメージにCOPYしない。
`proxyBinary`は作業領域、専用設定環境、`dataDir`などのマウント許可ルートの外に置く。
上の`data/bin/`は、次節の`dataDir`を`data/runner/`とする例に合わせた配置である。
Dockerを遠隔のサーバで動かす場合は、bind mountの参照先にも同じパスのバイナリが必要になる。

両DockerfileともVOLUMEを宣言しない。認証情報・鍵・トークンはビルド引数や環境変数、
COPYでイメージへ入れず、実行時にRunnerから渡す。
Dockerの呼び出しに`DOCKER_HOST`などが必要な場合は、次節の`container.runtimeEnv`に明示する。
launchdは対話シェルの環境を引き継がないため、ビルド時と同じDockerサーバに届く設定を使う。
`cpus: 4`と`memoryMiB: 8192`は仕様05の既定値で、Sandboxごとの上限である。swapへの超過は許さない。

`make verify`はDockerを呼ばず、Dockerfileの安全条件と版引数の必須検査を実行する。
実際のイメージビルド、CLIの起動、段の実行は、統合後にMac miniで別途確認する。
Runnerの登録、設定ファイルの作成、launchdへの登録はこのビルド手順には含めない。

## Runnerの設定と起動時heartbeat

設定の正本は`docs/specs/05-runner.md`の4.1節。起動と通信は同仕様の3.1・5・9節を参照する。

起動引数は`evaloom-runner -config <JSONファイル>`。
仕様表の必須項目を検査し、未知の項目、型が違う値、`null`、複数のJSON値を拒否する。
設定パスの既定値は設けない。launchdのテンプレートは`data/runner.json`を指定する。

Runner の登録とトークンファイルの作成は次のとおり。`evaloomd runner register`はトークンを**標準エラー出力**に1回だけ出す。
標準出力だけをリダイレクトすると、トークンが端末やログに表示され、ファイルは空になる（2026-11-22 実測）。
画面に出さないよう、標準エラー出力をファイルへ書き出す。

```sh
umask 077
data/bin/evaloomd -db data/evaloom.db runner register -name "Mac mini" mac-mini \
  2> data/runner.token.new >/dev/null
mv data/runner.token.new data/runner.token
wc -c < data/runner.token   # 44（43文字と改行）になる。中身は表示しない
```

```json
{
  "runnerId": "mac-mini",
  "controlPlaneUrl": "http://127.0.0.1:8080",
  "tokenFile": "/absolute/path/data/runner.token",
  "workspaceRoot": "/absolute/path/worktrees",
  "dataDir": "/absolute/path/data/runner",
  "secretsDir": "/absolute/path/data/runner/secrets",
  "microHarnessAuthFiles": {
    "codex": "/absolute/path/data/runner/codex/auth.json",
    "claude_code": "/absolute/path/data/runner/claude/.credentials.json"
  },
  "container": {
    "runtimePath": "/absolute/path/bin/docker",
    "image": "evaloom-harness:local",
    "proxyImage": "evaloom-proxy:local",
    "proxyBinary": "/absolute/path/to/evaloom-sandbox-proxy-linux",
    "cpus": 4,
    "memoryMiB": 8192
  }
}
```

パスはすべて絶対パスで指定する。
`microHarnessAuthFiles`は`dataDir`内に置く。既存のシンボリックリンクが外部を指す場合も拒否し、既存ファイルの権限は0600かを検査する。
`container.runtimeEnv`は任意の文字列のマップで、ランタイムCLIに渡す環境変数を指定する。
`workspaceRoot`と`dataDir`は、同一のディレクトリや親子のディレクトリを指定できない。シンボリックリンクの解決後も検査する。
`container.cpus`は省略すると4、`container.memoryMiB`は省略すると8192になる。いずれも0以下の値を拒否する。
旧設定の`worktreeRoot`・`harnessAuthFiles`・`defaultTimeouts`は未知の項目として起動を拒否する。
GitHub App の秘密鍵（`githubAppPrivateKeyFile`）、commit の作者（`commitAuthor`）、setup とテストの期限（`setupSec`・`testSec`）は
Git Publisher・setup・テストとともに software-engineer へ移したため、指定すると未知の項目として起動を拒否する（`docs/specs/19-routing-and-stages.md` 3.11）。
ディレクトリの作成、データディレクトリがGit管理外かの検証は、この実装単位では行わない。
データディレクトリは利用者がGit管理外に配置する。

- Runner IDの制約は登録コマンドに合わせる。接続先はHTTP(S)の絶対URLとし、認証情報、クエリ、フラグメントを含むURLを拒否する。パスを含む場合は、その下に`api/runners/{id}/heartbeat`を追加する。
- トークンファイルには登録コマンドが発行したトークンだけを保存する。前後の空白・改行を取り除き、既存の認証と同じ32バイトの正規base64url形式を確認する。トークンファイルは本人だけが読める権限（0600）で用意する。設定やトークンの読み込み失敗・形式不正では通信せず起動を中止する。
- bootIdは起動ごとに生成する16バイトの暗号学的乱数を小文字hexで表し、プロセス内の再送では同じ値を使う。ファイルに保存しない。
- heartbeatには`Authorization: Bearer <token>`を付ける。実行中IDが無いときも`runningExecutionIds`は空配列で送る。応答の`cancelExecutionIds`に対応する登録済みExecutionの中止関数を呼ぶ。未知・終了済みのIDは無視し、中止後も終了処理が登録を解除するまでは実行中IDとして送る。中止関数は繰り返し呼べるものを登録する。
- HTTP要求全体の上限は5秒とし、終了要求のcontextでも通信を中断する。リダイレクトは追わない。heartbeatの応答は200とJSONの中止ID配列を必須にし、1MiBまで読み込む。通信失敗、非200、応答不正では実行中Executionを止めず、エラーを返す。起動時の送信に失敗してもプロセスは次回の送信を待つ。エラー出力にはトークンや応答本文を含めない。
- AdapterとSandboxの停止・`cancelled`の報告はタイムアウトとキャンセルの実装単位で扱う。

## Runnerのpullループと同時実行上限

正本は`docs/specs/05-runner.md`の3.2・9節と`04-task-lifecycle.md`の3.3節。
以下の待機間隔と未実装工程の扱いは、今回の実装上の選択である。

- 起動直後にheartbeatを送り、成功した場合だけ空き枠を確認してclaimを1回送る。各周回の通信後に5秒待つ。実行中が2本でもheartbeatは続ける。起動直後のheartbeatに失敗した場合も、成功するまでclaimせず、bootIdによる前回起動の回収を先に行う。
- claimは同じ接続先の`api/runners/{id}/claim`へBearerトークン付きでPOSTする。要求全体の上限は5秒、リダイレクトは禁止。HTTP 204は仕事なしとして待機する。HTTP 200は最大1MiBのJSONを読み、Execution IDとTask IDを必須にする。それ以外のステータスや応答不正はログに出し、次の周回へ進む。応答本文やトークンはログに含めない。
- Runnerは登録済みExecutionと通信中のclaimの予約枠を合わせて2本までに制限する。claimが仕事なし・エラーなら予約枠を解放し、実行処理を呼ばない。仕事があれば中止関数を登録して別のgoroutineで実行処理を呼ぶ。処理が戻った後に登録を解除する。同じRunnerでpullループを重複起動することは拒否する。
- 通信失敗では実行中の処理を止めない。次の周回でheartbeatとclaimの通信を再試行するが、取得済みExecutionを再実行しない。中止指示ではそのExecutionのcontextを中止し、実行処理が戻るまでは枠とheartbeatのIDを保持する。終了要求では通信と各実行処理のcontextを中止し、開始済みの実行処理が戻るのを待つ。
- `Runner.Run`はclaimの入力とcontextを実行関数へ渡す。実行関数は処理停止と結果報告を終えてから戻る契約とする。
  開発の工程（worktree、setup、テスト、Gate 2・3、Git Publisher）と、それを並べた旧14工程の実行器は software-engineer への切り替えで消した（`docs/specs/19-routing-and-stages.md` 3.11）。
  段の枠の実行器ができるまで、CLIは取得したExecutionを`failed`（`config_error`、「段を動かす仕組みがまだ無いため実行できない」）として報告する。仕事を成功扱いにしない。

## Runnerのログ収集と再送

正本は`docs/specs/05-runner.md`の3.8・6・9節、イベント形式は
`02-data-model.md`の5.3節。以下はログ収集の実装上の選択である。

- 段の実行器は`StageInvocation.NewLog(registrar)`で、その段の鍵の除外を設定したログを作る。streamは`prepare`・`work`・`check`・`publish`で、Runner自身の出力は`Runner.NewLog(executionID, "runner", registrar)`を使う。stdoutとstderrをそれぞれ`Log.Read`へ渡して並行に読める。別のgoroutineで`Log.Deliver(ctx)`を動かし、全readerの終了後に`Log.Finish(redacted)`を呼ぶ。送信が終了するまでDeliverを待つ。段のcontextが中止されても、送信用contextを別に保持すればログを送れる。CLIから段の枠への接続は別の実装単位で行う。
- Runnerは`dataDir/logs/<ULID>.log`を新規作成する。既存ファイルを上書きしない。親ディレクトリは0700、ファイルは0600。書き込みはバッファせず、終了時にSyncして閉じる。LF・CRLFをLFへ統一し、末尾に改行のない行にもLFを付ける。空行と64KiBを超える行も収集する。同じstream内ではファイルへの書き込み順に送る。stdoutとstderrの間の順序はreaderが行を書き込んだ順になる。
- Deliverはファイルを読み、最大100行、通常256KiBまでを1バッチで送る。1行が256KiBを超える場合は、その行を分割せずに送る。全履歴をメモリに積まない。新着確認と送信失敗後の再試行は1秒間隔。HTTP要求全体の上限は既存の5秒で、Bearer認証とリダイレクト禁止も共通とする。送信処理が待機・失敗してもreaderはファイルへの書き込みを続ける。書き込み・読み取り・Syncの失敗は呼び出し元へ返す。
- `POST /api/executions/{id}/events`は`{"events":[{"sourceId":"<log ULID>:<行先頭のbyte offset>","stream":"work","text":"出力行"}]}`を受け、204を返す。1要求は1〜100行。textは改行を含めず、SSEのpayloadも`sourceId`・`stream`・`text`とする。SSEのevent idは従来どおりDBの連番を使う。RunnerにControl PlaneのDB接続を持たせない。
- Control Planeは既存の`execution_events.payload`のsourceIdをExecution内で照合し、重複を排除する。新しいテーブルや列は追加しない。同じExecutionで同じID・payloadの再送は204、同じIDで内容を変えた要求は409。バッチの一部だけは保存しない。認証したRunnerの所有権を同じトランザクションで確認する。終了済み・過去のExecutionにも所有するRunnerの未送信ログを受け付ける。別Runnerの報告は403と監査記録を返す。
- 全行の送信とFinishの完了後、Deliverは`ArtifactRegistrar.RegisterLogArtifact`を呼ぶ。registrarにnilを渡すとRunner自身のHTTP登録を使う。Runnerは`POST /api/executions/{id}/artifacts`へ`application/octet-stream`でファイルの内容を送り、クエリに`artifactId`・`stage`・`kind`・`name`・`redacted=0/1`を付ける。Control Planeは保存した内容からSHA-256とサイズを計算する。同じExecution・ID・SHA-256の再送は204、異なる内容は409、別Runnerは403と監査記録になる。
- Control Planeの保存先と本文上限は`evaloomd -data-dir <保存先> -artifact-max-bytes <正のバイト数>`で明示する。保存先はGit管理外に置く。両方とも未指定の場合、既存APIは起動するが成果物登録は500で拒否する。既定値が仕様で未確定のため、保存先と上限を暗黙に選ばない。片方だけの指定や負の上限は起動時に拒否する。
- イベント・Artifactの送信失敗は終了後も再試行する。Deliverのcontextを中止すると送信を止め、ローカルファイルを保持する。同じLogでDeliverを再度呼ぶと先頭から読み直し、保存済みイベントのsourceIdで重複を排除する。Runnerプロセス自体の再起動時にログを自動回収する処理は含めない。既存仕様どおり最初のheartbeatで前回のExecutionをinterruptedにする。
- 機密情報の除外はRead内で行う。置換後の内容だけをファイルへ書き、Deliverもそのファイルからeventsを作る。置換があればArtifactのredactedをtrueにし、Finish(false)でも取り消さない。Finish(true)は呼び出し元で除外処理を通した場合の情報を引き継ぐ。

結合テストは実際の認証・events受信・SSEを通し、出力の読み取り中にSSEへ届くことを確認する。Artifact登録は実際のHTTP経路でも確認し、保存した内容・SHA-256・サイズ・kind・redactedを照合する。
HTTPサーバーとDBを閉じている間にログを読み、同じDB・URLで再開して全行が届くことも確認する。
保存成功後にHTTP応答だけを失わせ、再送でイベントが増えないことも検証する。

## Runnerログの機密情報除外

正本は`docs/specs/05-runner.md`の3.5節。以下はQ24を含む実装時の選択である。

- Runnerトークンは自動で除外する。工程が保持するGitHub・モデルAPIなどの認証情報は`NewLog`の追加引数へ値を渡す。現在のRunnerが読み込む秘密値はRunnerトークンだけであり、追加の設定項目や環境変数の自動収集は設けない。秘密値の一覧はログ作成時にコピーする。
- 値は大文字・小文字を区別したバイト列の完全一致で置換する。値が長い文字列の一部として現れた場合も、その値全体を置換する。値の一部分だけの出力、エンコード・変形された出力は対象にしない。空の値は無視する。同じ位置で複数の値が一致したら最長を採用する。
- ログと秘密値のCRLFを既存ログ形式のLFへ統一して照合し、同じRead入力のチャンク・行の境界をまたぐ値も置換する。これにより、保存時の改行統一で秘密値が再現される場合も除外する。stdoutとstderrなど別々のRead入力は連結して照合しない。複数行の秘密値は改行を含めて1つの`[REDACTED]`へ置換する。
- 既知形式は、まず大文字・小文字を区別しない`Authorization:`と`Proxy-Authorization:`のコロン後から行末までを除外する。ヘッダー名とコロンは残す。コロン前の空白・タブも受け付ける。折り返されたヘッダーの継続行はこのパターンの対象にしない。
- PEM形式は`-----BEGIN PRIVATE KEY-----`、およびRSA・EC・OPENSSH・ENCRYPTEDなど大文字英数字の語を前置したPRIVATE KEYの開始から、同じ種別のENDまでを除外する。行途中の開始・終了にも対応する。開始位置へ`[REDACTED]`を出し、内部の改行だけを残す。ENDが無ければ、そのRead入力のEOFまたは読み取りエラーまでを除外する。公開鍵や証明書は対象にしない。
- PEM・ヘッダーを先に除外し、その出力へ秘密値の照合を行う。読み取り途中の内容を未加工のファイルや再送用データへ保存しない。入力エラーは内容を含まない固定のエラー文で返す。

結合テストはharness・setup・testで、秘密値・ヘッダー・複数行の秘密鍵が保存ログとeventsから除外されることを確認する。ArtifactRegistrarへredacted=trueが渡ること、およびHTTP経由で保存した行のredactedが1になることも確認する。

## macOS通知ヘルパーのビルド・署名・配置

通知方式の正本は`docs/specs/12-notification.md`の3.3節。
上記のバイナリとplistの生成に続けて、ログイン中の本人のアカウントで実行する。
Swiftコンパイラを含むXcode Command Line Toolsが必要になる。
`make verify`はこのビルド・署名・配置や実通知を実行しない（URLの許可範囲のテストだけが一時ディレクトリでSwiftをコンパイルする）。

リポジトリのルートで、毎回新しいビルド先を作る。

```sh
mkdir -p data
notify_build_dir="$(mktemp -d "$PWD/data/notification-build.XXXXXX")"
notify_app="$notify_build_dir/Evaloom Notifications.app"
mkdir -p "$notify_app/Contents/MacOS"
cp -f backend/launchd/notification-helper/Info.plist "$notify_app/Contents/Info.plist"
xcrun swiftc -O -framework AppKit -framework UserNotifications \
  -module-cache-path "$notify_build_dir/module-cache" \
  backend/launchd/notification-helper/URLPolicy.swift \
  backend/launchd/notification-helper/main.swift \
  -o "$notify_app/Contents/MacOS/evaloom-notification-helper"
plutil -lint "$notify_app/Contents/Info.plist"
codesign --sign - "$notify_app"
codesign --verify --strict --verbose=2 "$notify_app"
```

次の処理で`~/Applications/Evaloom Notifications.app`に配置する。
同名のアプリがある場合は上書きせず失敗する。更新する場合は既存アプリを確認し、
本人が退避してから実行する。`/tmp`内のアプリからは通知許可を得られなかったため、
ビルド先から起動せず、配置後のアプリを使う。

```sh
python3 - "$notify_app" <<'PY'
from pathlib import Path
import shutil
import sys

target = Path.home() / "Applications" / "Evaloom Notifications.app"
target.parent.mkdir(parents=True, exist_ok=True)
shutil.copytree(sys.argv[1], target)  # 既存の配置先は上書きしない
PY
```

初回は配置したアプリを起動し、本人が通知を許可する。
システム設定の「通知」で「Evaloom Notifications」の許可も確認する。
以下の`task-001`とポートは、確認するタスクとevaloomdの実ポートに置き換える。

```sh
/usr/bin/open -n -a "$HOME/Applications/Evaloom Notifications.app" --args \
  'evaloom: 完了' "$(printf '通知の確認\ntask-001\nsucceeded')" \
  'http://127.0.0.1:8080/tasks/task-001'
```

ヘルパーは`LSUIElement`を指定してDockに出さず、`UNUserNotificationCenter`で
通知する。クリック時は通知に保存したタスクURLを`NSWorkspace`で開く。
タスクの通知では`http://127.0.0.1:<port>/tasks/<taskId>`、
判断待ちでは`http://127.0.0.1:<port>/decisions/<decisionId>`を開く。
Linearの照会の失敗の通知（仕様15の6章）とLinearコメントの送信の認証エラーの通知（仕様16の3.4.3）はタスクを持たないため、
Dashboardの`http://127.0.0.1:<port>/`（パスが`/`だけ）も受け付ける。それ以外のURLは拒否する。
許可範囲（仕様12の3.6）の検査は`notification-helper/URLPolicy.swift`にあり、起動時の引数とクリック時に
通知へ保存したURLの両方を検査する。起動時に拒否したURLでは通知を出さず、結果を`invalid_arguments`にする。
`make verify`の`go test`（`backend/launchd/notification_helper_test.go`）が、macOSでSwiftコンパイラがある場合に
この検査をコンパイルして受け付けと拒否を確かめる（実通知は出さない）。
Linearの照会の失敗の本文は分類（`auth`・`rate_limited`・`network`・`other`）と連続失敗回数だけ、
Linearコメントの送信の認証エラーの本文は`auth`だけとする。
既に配置したヘルパーが古い場合は、作り直して配置し直す。
通知登録後は60秒待って終了する。通知センターからのクリックでmacOSが再起動した
場合も、通知を追加せず応答を受け付ける。

evaloomdはmacOSで`macos`経路だけを登録し、配置先のアプリを`open -n -a`で起動する。
本文に使うのはタスクの件名・ID・分類だけで、出力ラベル・残りの件数・URL・理由・停止した段・Execution IDは使わない。
通知要求の本文をそのまま渡さず、macOS用に許可した項目から組み立て直す。
判断待ちの分類には種類と検証済みの原因を使う。終端通知では検証済みのエラー分類を使い、値がない場合は通知対象の状態を使う。
完了の分類は`succeeded`とする。これらの表示形式と待ち時間は実装時の判断であり、仕様の固定値ではない。

`open`の成功だけでは通知の許可を確認できない。
evaloomdは呼び出しごとに権限0700の一時ディレクトリを作り、
`EVALOOM_NOTIFICATION_RESULT`環境変数に結果ファイルのパスを設定する。
`open`が環境変数を新しいアプリに引き継ぐため、件名・本文・URLの3引数は変えない。
ヘルパーは[通知許可の取得](https://developer.apple.com/documentation/usernotifications/unusernotificationcenter/requestauthorization(options:completionhandler:))と
通知登録を終えてから、固定コードをファイルに原子的に書き込む。
`sent`以外の結果、起動失敗、結果待ちの30秒超過はNotifierのエラーとして返す。
ファイルは成功・失敗どちらでも削除する。許可拒否を成功扱いせず、既存のDispatcherへ
エラーを返す。失敗イベントは既存のDispatcherが記録し、Dashboardの通知失敗一覧へ反映する。

## launchdへの登録と実機確認

ビルド・署名・配置と通知許可の確認を済ませてから、生成済みplistを本人のguiドメインへ登録する。
既に同じラベルを登録している場合は、この登録手順を繰り返さない。

```sh
launchctl bootstrap "gui/$(id -u)" "$PWD/data/launchd/org.evaloom.evaloomd.plist"
launchctl bootstrap "gui/$(id -u)" "$PWD/data/launchd/org.evaloom.evaloom-runner.plist"
```

起動したevaloomdでタスクを完了または失敗させ、デスクトップへの表示と、
通知をクリックした際にそのタスクの詳細画面が開くことを確認する。
判断待ちも作り、クリックで`/decisions/<decisionId>`が開くことを確認する。
本文にはタスクの件名・ID・分類だけが表示され、出力ラベルや理由、停止した段が表示されないことを確認する。

通知を許可しない状態でも試す。タスクの状態はそのままで、evaloomdのログと
`notification_failed`イベントの`reason=permission_denied`に失敗が記録されることを確認する。
その後、通知許可を戻し、別のタスクまたは判断待ちで通知する。失敗した通知は再送しない。
クリックの確認は表示直後と60秒以上経ってヘルパーが終了した後の両方で行う。
これらは`make verify`の範囲外の手動確認とする。

## 別の端末からのアクセス（Tailscale）

仕様の正本は`docs/specs/18-remote-access.md`の3.1と3.2。
管理画面は tailnet の中だけに、Mac mini の端末名の8443番`https://orionmac-mini.tail7b6418.ts.net:8443`で出す。
同じ端末名の443番は NEXUS が使っている。Tailscale Services とタグは使わない。Funnel（インターネットへの公開）も使わない。

2026-12-24 に、前の住所`https://evaloom.tailb76d84.ts.net`（Tailscale Services の`svc:evaloom`、2026-11-21 に設定）からこの形に変えた。
本人の Tailscale のアカウントが uslab.jp（tailnet は`tailb76d84`）から Gmail（`tail7b6418`）に変わり、本人が新しい方を使い続けると決めたため。前の住所は使えない。

### Mac mini

Tailscale の CLI は`/Applications/Tailscale.app/Contents/MacOS/Tailscale`にある。

```sh
TS=/Applications/Tailscale.app/Contents/MacOS/Tailscale
# 端末名の8443番を evaloomd へ中継する。443番の NEXUS の設定は変わらない
$TS serve --bg --https=8443 http://127.0.0.1:8080
# 443番（NEXUS）と8443番（evaloom）の両方が「tailnet only」で出ることを確かめる
$TS serve status
```

`$TS serve reset`は NEXUS の443番の設定も消すので使わない。8443番だけを止めるときは`$TS serve --https=8443 off`を使う。

### evaloomd

evaloomd に、許可する名前を起動オプション`-remote-host`で1つだけ渡す（指定が無いと`127.0.0.1:<port>`以外の Host を 403 にする）。
443番以外で出すときは`名前:ポート`の形で渡す。443番で出すときはポートを付けない（ブラウザが Host と Origin から443を省くため、`:443`は起動時にエラーになる）。

ポート付きの値は、2026-12-24 の変更を含む版の`evaloomd`だけが受け付ける。古い版に渡すと起動時にエラーで終了し、launchd が起動を繰り返す。必ずバイナリを入れ替えてから plist を変える。

「ビルドとplist生成」で作った plist は`-remote-host`を含まない。次の手順は、すでにあれば値を置き換え、無ければ足してから登録し直す。

```sh
P=~/Library/LaunchAgents/org.evaloom.evaloomd.plist
cp "$P" ~/org.evaloom.evaloomd.plist.prev-$(date +%Y%m%d%H%M)
python3 - "$P" <<'PY'
import plistlib
import sys

path = sys.argv[1]
name = "orionmac-mini.tail7b6418.ts.net:8443"
with open(path, "rb") as source:
    config = plistlib.load(source)
args = config["ProgramArguments"]
if "-remote-host" in args:
    args[args.index("-remote-host") + 1] = name
else:
    args += ["-remote-host", name]
with open(path, "wb") as target:
    plistlib.dump(config, target)
PY
plutil -lint "$P"
launchctl bootout "gui/$(id -u)/org.evaloom.evaloomd"
launchctl bootstrap "gui/$(id -u)" "$P"
```

確かめ方: Mac mini で`curl -s -o /dev/null -w '%{http_code}\n' -H 'Host: orionmac-mini.tail7b6418.ts.net:8443' http://127.0.0.1:8080/`が 200 を返す。
tailnet の別の端末で`https://orionmac-mini.tail7b6418.ts.net:8443`を開き、「本人のパスワード設定」で設定した ID とパスワードでログインできる。

Cookie はポートで分かれないため、同じ端末名の NEXUS と evaloom の Cookie は互いに相手にも送られる。名前は NEXUS が`nexus_device`、evaloom が`evaloom_session`で重ならない（2026-12-24 にソースで確認）。この端末名でほかのサービスを出すときは、Cookie の名前が重ならないことを確かめる。
