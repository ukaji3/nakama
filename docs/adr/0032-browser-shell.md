# ADR 0032: 管理画面から、`nakama aws shell` と同じシェルをブラウザのタブで開く

- Status: Accepted
- Date: 2026-12-19
- Issue: [#167](https://github.com/ukaji3/nakama/issues/167)
- 関連: ADR 0031 (管理画面。決定 7 で shell を画面に載せなかった。この ADR で改める)、ADR 0014 (shell の再接続)、ADR 0009 (ubuntu でログインする)、ADR 0021 (コマンドモードの独自のセッションの処理)、ADR 0029 (ルーター)

## Context

管理画面のインスタンスの一覧では code と kirocrew を開けるが、シェルは開けない。ADR 0031 の決定 7 は、shell を「対話の端末。code-server のターミナルを案内する」として載せなかった。しかし、bare のインスタンスには code-server が無い。また、ブラウザから使う利用者が増える想定で、利用者から次の要望があった。

- 一覧で shell を選べるようにする。機能は `nakama aws shell` (旧 `connect`) と同じで、code / kirocrew と同じく別のタブでシェルを使う。
- コピー & ペースト、日本語などの多言語の表示、色の表示など、端末の基本の機能を備える。

`nakama aws shell` の作りと、ブラウザの端末に使うライブラリーを先に調べた。

- `shell` は、`AWS-StartInteractiveCommand` (`exec sudo su - ubuntu`) の `StartSession` を監督し、セッションそのものは隠しコマンド `nakama aws session-runner` の子プロセスで動かす。同梱のプラグインは、セッションの終わりにプロセスを `os.Exit` で終えるためである (ADR 0014)。
- 子の中では、プラグインの ShellSession が端末を扱う。unix では標準入力を `stty` で cbreak にして読み、端末の大きさを 500 ミリ秒ごとに `GetSize` で調べる。Windows ではキーをコンソールの API (`keyboard` パッケージ) で読み、パイプからは読めない。
- コマンドモードは、すでに ShellSession の代わりに独自の処理 (`commandSession`) を `Standard_Stream` に登録している (ADR 0021)。同じやり方で、ブラウザ用の処理に差し替えられる。
- xterm.js 6.0.0 (MIT、2025-12-22) が最新である。配布物には ES モジュールの組み上がったファイル (`lib/*.mjs`) があり、npm のビルドの手順は要らない。`xterm.mjs` は 345 KB。中を確かめると、`createElement("style")` が 4 か所あり、`<style>` を実行時に作る。管理画面の CSP (`style-src 'self'`) のままでは、その指定が効かない。
- ルーターは code-server の WebSocket を中継している (ADR 0029)。管理画面のサーバーは `ReadHeaderTimeout` だけで、長くつながる接続を切らない。

## Decision

1. **方式**: ブラウザの端末は xterm.js で描き、管理画面のプロセスが SSM のセッションを張る。
   - 管理画面は `shell` と同じ文書・同じコマンド (`connectDocument`) で `StartSession` を呼び、`session-runner` の子を動かし、切れたら最大 5 回つなぎ直す (`superviseSession` を共有する。`superviseSessionWith` でフックを渡す)。再接続の知らせ (`connection lost; reconnecting ...`) と子の標準エラー (`Starting session with SessionId: ...`) は、`shell` が端末に出すのと同じく、タブの端末に出す (改行は CRLF にする)。
   - 子は新しい「ブラウザ」のモード (`sessionModeBrowser`) で動き、`browserSession` を `Standard_Stream` に登録する。標準入力からフレーム (種類 1 バイト、長さ 4 バイト、中身。入力か端末の大きさ) を読み、入力は 1024 バイトずつ、大きさは `Size` のメッセージで送る。インスタンスの出力は標準出力にそのまま書く。標準入力が終わると子は終わる。これが管理画面からシェルを閉じる方法で、そのあと監督が API の `TerminateSession` を送る (プラグインの `TerminateSession` は既定の資格情報のチェーンを使うので使わない)。インスタンスの側で exit したときは送らない。
   - 子はコンソールを使わないので、Windows では DETACHED_PROCESS で起動する (Issue #126 の規則)。
   - インスタンスの側は変えない。既存のインスタンスでもそのまま使える。
2. **依存**: `@xterm/xterm` 6.0.0、`@xterm/addon-fit` 0.11.0 (タブの大きさに合わせる)、`@xterm/addon-unicode11` 0.9.0 (日本語と絵文字の文字幅)、`@xterm/addon-web-links` 0.12.0 (URL をクリックで開く) の `lib/*.mjs` と `xterm.css` を、`internal/panel/assets/vendor/xterm/` に置く。`scripts/vendor-xterm.sh` が npm の tarball を取り、レジストリーの sha512 の integrity と比べてから写し、`PINNED.md` と `MANIFEST` を書く。`tools/gen-third-party-notices` は `MANIFEST` を読み、ライセンスを THIRD-PARTY-NOTICES に載せる。WebGL と clipboard (OSC 52) のアドオンは入れない。バイナリは約 0.4 MB 増える。
3. **画面と CSP**: ボタンは一覧 (running の vscode と bare の行) と詳細の「開く」に置く。`target="_blank"` のフォーム (CSRF 付き) が `POST /open/shell/<名前>` に送り、管理画面はシェルを記録して `/shell/<id>` (id は 128 ビットの乱数) へ 303 で送る。シェルはそのページの WebSocket がつながったときに始める。シェルのページだけ、CSP の `style-src` に `'unsafe-inline'` を足し、`connect-src` に `ws://control.nakama.localhost:<ポート>` (と、HTTPS で配ったときに shell.js が使う `wss://` の形) を明示する。スクリプトは `'self'` だけのまま (インラインのスクリプトは無い)。端末の出力は xterm.js が文字として描くので、HTML として解釈される経路は無い。ほかのページの CSP は変えない。
4. **WebSocket の検査**: `GET /shell/<id>/ws` は、ほかのページと同じ Host・OS のユーザー・セッション・埋め込みの検査に加えて、管理画面自身の Origin を求め、`Sec-Fetch-Site` があれば `same-origin` を求める。WebSocket は CORS に縛られず、`*.nakama.localhost` はすべて同じサイトなので、code-server の中のページからも Cookie 付きでつなげてしまうからである。シェルは開いたセッションのものだけで、ほかのセッションには 404 を返す。
5. **寿命**: タブを閉じるか読み直すと (WebSocket の 1001)、シェルを終える。その前にページの `beforeunload` で「ページを離れますか」を出す。ほかの理由で切れたとき (ルーターの入れ替えなど) は、シェルを 60 秒残す。タブは受け取った出力のバイト数を付けて自動でつなぎ直し、管理画面はその後の出力を送る。管理画面は出力の末尾 1 MiB を持つ。つながっているタブが 1 MiB より遅れると、出力を捨てずにシェルを待たせる (遅い端末と同じ)。同じシェルに 2 つ目の接続が来ると、前の接続には `replaced` を送って閉じる (複製したタブが取り合わないように、前のタブはつなぎ直さない)。ログアウト、管理画面のセッションの期限 (1 分ごとに調べる)、管理画面の停止 (`Server.Close`、最大 10 秒、各シェルの `TerminateSession` を待つ。始めている途中のシェルも待ち、停止の後はシェルを始めない) でもシェルを終える。シェルへの入力は管理画面を使っていると数え、セッションのアイドルの時間を延ばす。
6. **キー**: macOS では Cmd+C / Cmd+V がブラウザのもので、Ctrl+C は ^C (ターミナルと同じ)。ほかの OS では、選択があるときの Ctrl+C と Ctrl+Shift+C がコピー、選択が無いときの Ctrl+C が ^C、Ctrl+V と Ctrl+Shift+V が貼り付け (プログラムが求めれば bracketed paste)。Ctrl+C のコピーの後は選択を外し、次の Ctrl+C が ^C になるようにする。Ctrl+V を貼り付けに使うので、vim の Ctrl+V (矩形選択) は Ctrl+Q を使う (VS Code や Windows Terminal と同じ)。右クリックはブラウザのメニュー。URL はクリックで、元のタブに触れない新しいタブ (`noopener`) に開く。
7. **表示**: 配色は暗い色で固定する (VS Code の端末の色)。管理画面は OS の明暗に合わせるが、プログラムは暗い背景を前提に ANSI の色を選び、明るい背景では黄色などが読みにくい。フォントは OS の等幅のフォントで、日本語はフォールバックのフォントで 2 セルに描く。スクロールバックは 10,000 行。タブの題名は `shell <名前>`。
8. **上限とログ**: 同時のシェルは管理画面全体で 16 まで (17 個目は 429 のページ)。ページがつながらないまま 60 秒たったシェルと、終わってから 60 秒たったシェルは、次に開くときに消す。入出力の内容は記録しない。管理画面のログには、開始・終了・失敗だけを書く。

## Consequences

- bare のインスタンスでも、ブラウザだけでシェルを使える。動きは `nakama aws shell` と同じで、ubuntu ユーザー、同じ再接続、同じアイドルの時間切れ (Session Manager の設定。nakama は変えない) になる。
- シェルは管理画面のプロセスの子として動くので、管理画面のウィンドウを閉じるとシェルも終わる (タブには「管理画面との接続が切れました」と出る)。時間のかかる作業は、今までどおりインスタンスの tmux などで守る。
- 埋め込んだ JavaScript を更新する手順 (`scripts/vendor-xterm.sh`) が増える。npm のビルドは要らない。
- シェルのページだけ、CSP がインラインのスタイルを許す。
- Firefox、Safari (macOS 26)、Windows の実機での確認は利用者が行う。

## 確認

- `internal/service/browser_shell_test.go`: フレームの往復・上限・途中で切れた入力、`browserSession` (入力の分割と間隔、`Size` のメッセージ、出力、入力の終わりと `Stop` での終了、`Standard_Stream` の登録)、本物の子プロセス (テストのバイナリを `session-runner` として起動) でのフレームの受け渡し、監督 (`shell` と同じコマンド、最初の大きさ、再接続で新しいセッションが最新の大きさで始まること、再接続の知らせ、exit と失敗と Close のときの `TerminateSession`、開いた要求の context が終わってもシェルが続くこと、コンソールを使わないこと)。
- `internal/panel/shell_test.go`: ボタン、記録とページ、CSP、ほかのセッション、CSRF と兄弟のホストからの POST、上限、配る静的ファイル (ライセンスなどは配らない)、WebSocket の検査 (セッション、Origin、`Sec-Fetch-Site`、Host)、入力と大きさと出力と終わり、開けないときのエラー、切れた後の再接続で抜けた出力だけを送ること、タブを閉じたとき、戻らないとき、2 つ目の接続、ログアウト、Close、バッファーのあふれ (`gap`)、つながっているタブを待つこと。
- `tools/gen-third-party-notices`: `MANIFEST` の読み取り、コンポーネントごとのライセンス、置いたライセンスのファイルがすべて `MANIFEST` にあること。
- `tools/gen-panel-screenshots`: シェルの画面 (`browser-shell`) を撮る。CI では HTTP と WebSocket でデモのシェルの出力を確かめる。デモの出力にも、文書用の範囲の外のアドレスが無いことを確かめる。
- headless の Chrome 158 で、デモのバックエンドの管理画面を操作して確かめた: 開いたときに端末にフォーカスがある、入力と Enter、IME の確定 (確定前の文字は送らない)、選択が無い Ctrl+C の ^C、Ctrl+V の貼り付け (^V を送らない。改行は CR になる)、選択がある Ctrl+C のコピー (何も送らず、選択を外す)、Ctrl+Shift+C のコピー、タブの大きさの変更、サーバー側で接続を切ったときの同じシェルへの再接続と抜けた出力、離れるときの確認と、離れるとシェルが終わること。

## Alternatives considered

1. **インスタンスに ttyd を入れて、ルーター経由で開く**: code / kirocrew と同じ形になる。退けた理由: 既存のインスタンスに update が要り、インスタンスで待ち受けるサービスと、その認証と更新が 1 つ増える。`shell` の再接続や ubuntu への切り替えを別に作ることになる。
2. **手元の PTY で `nakama aws shell` を動かし、PTY をブラウザにつなぐ**: CLI のコマンドをそのまま使える。退けた理由: Windows では ConPTY を `CreateProcess` から自前で扱う必要がある (Go の `SysProcAttr` には無い)。端末の処理が手元とブラウザの 2 段になり、大きさの変更もプラグインの 500 ミリ秒ごとの調べ方に縛られる。
3. **code-server のターミナルを案内する** (ADR 0031 の決定 7): bare のインスタンスで使えず、要望と違う。
4. **切断ですぐにシェルを終える**: ルーターの入れ替え (別の版の CLI が code を実行したとき) でシェルが消える。
5. **tmux のように、タブを閉じてもシェルを残す**: タブを閉じたのにセッションと子が残り、気づかないまま上限に達する。インスタンスで tmux を使えば同じことができる。
6. **WebGL のアドオン**: 描画は速くなるが、文脈を失ったときの扱いが要る。DOM の描画で足りる。
7. **端末の配色を OS の明暗に合わせる**: 明るい背景で ANSI の黄色や明るい色が読みにくい。

## References

- Issue #167
- xterm.js 6.0.0 (`@xterm/xterm`、MIT)、`@xterm/addon-fit` 0.11.0、`@xterm/addon-unicode11` 0.9.0、`@xterm/addon-web-links` 0.12.0
- RFC 6455 (WebSocket、7.4.1 の 1001 Going Away)
- W3C Content Security Policy Level 3 (`'self'` と ws: / wss:)
