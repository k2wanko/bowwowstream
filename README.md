# bowwowstream

CPU が少なく、GPU も画面もなく、外への通信が絞られた Linux から RTMP/RTMPS で配信するツールです。最初の対象は [Muse](https://muse.ai/) の VM です。

日本語 · [English](README.en.md)

- **バイナリ1つで動きます。** Go の静的バイナリなので、glibc の版も Python も要りません。x86-64 と arm64 の Linux 向けです。
- **エンコードは ffmpeg、送信は bowwowstream。** ffmpeg が H.264/AAC の FLV を作り、bowwowstream が RTMP の送信を受け持ちます。Muse の VM には ffmpeg が最初から入っています。
- **絞られたネットワークを通ります。** 直接の TCP 接続と、HTTP プロキシの CONNECT トンネルの両方を使えます。`auto` ではプロキシが設定されていればそちらを先に試します。
- **切れてもつなぎ直します。** 接続が切れたときも、途中のプロキシに黙って捨てられて15秒データが流れないときも、ストリームの情報とデコーダの設定を送り直し、キーフレームから配信を再開します。Muse のように約2時間で接続を切るネットワークのために、常駐配信は110分ごとに配信を終えずに接続だけを張り替えます。
- **配信キーを表に出しません。** キーはファイルか環境変数から読めます。ログには `ab****yz` のように伏せて出します。
- **常駐して、VM が入れ替わっても戻ります。** `start` で裏で配信を続け、画像・字幕・音声(WAV など)をコマンドで差し替えます。エンコーダは1本のままなので、差し替えても配信は切れません。設定はホームに残し、`resume` か `~/.bashrc`・`~/.profile` の数行で新しい VM でも再開します。
- **`doctor` で詰まる場所がわかります。** CPU(AVX-512 を x264 が使っているかを含む)、ffmpeg、DNS、直接接続、プロキシ、TLS、RTMP の接続までを順に試し、何を許可すればよいかを示します。キーは送りません。

> エージェントへ:このリポジトリを渡されて配信を頼まれたら、[skills/bowwowstream/SKILL.md](skills/bowwowstream/SKILL.md) を読み、その手順に従ってください。

## インストール

Linux(x86-64 または arm64)で次を実行します。

```sh
curl -fsSL https://raw.githubusercontent.com/k2wanko/bowwowstream/main/install.sh | sh
```

`~/.local/bin/bowwowstream` から使えるようになります。もう一度実行するか `bowwowstream update` で最新版に更新します。リリースの tar.gz は `SHA256SUMS` と照合してから展開します。

ソースからビルドするには Go 1.22 以降で `go build .` を実行します。

## クイックスタート

```sh
# まず経路を確かめる(キーは送らない)
bowwowstream doctor rtmps://a.rtmps.youtube.com/live2

# テスト映像を1分だけ流して、配信先に映るか確かめる
echo 'xxxx-xxxx-xxxx-xxxx' > ~/.youtube.key && chmod 600 ~/.youtube.key
bowwowstream stream --test-pattern --duration 1m --key-file ~/.youtube.key rtmps://a.rtmps.youtube.com/live2

# 動画ファイルを繰り返し流す
bowwowstream stream --loop --key-file ~/.youtube.key video.mp4 rtmps://a.rtmps.youtube.com/live2

# 静止画と音声(ラジオ風)
bowwowstream stream --image cover.png --audio radio.mp3 --loop --key-file ~/.youtube.key rtmps://a.rtmps.youtube.com/live2

# 自分の ffmpeg コマンドの出力をそのまま送る
ffmpeg -re -i in.mp4 -c:v libx264 -preset veryfast -g 60 -c:a aac -f flv - | bowwowstream stream --flv - rtmp://live.twitch.tv/app/KEY
```

### 常駐配信(エージェントから操作する)

```sh
bowwowstream start --preset low --key-file ~/.youtube.key rtmps://a.rtmps.youtube.com/live2
bowwowstream image cover.png          # 画像を差し替える(最初は黒)
bowwowstream caption "今日のテーマ"    # 下に字幕を出す。--clear で消す
bowwowstream play talk-001.wav bgm.mp3 # 音声をキューに積む(空のあいだは無音)
bowwowstream status                    # 状態、速度、表示中の画像、再生中の音声、キュー
bowwowstream stop
```

### アバターで話す(v0.4.0)

外付けのスクリプトでやっていた「待機⇄会話」のアバター表示を本体で持ちます。

```sh
bowwowstream avatar check ./pack       # 素材を確かめる(全フレームをデコード、解像度・背景・尺・頭の位置)
bowwowstream avatar ./pack             # アバターに切り替える(--clear で画像に戻る)
bowwowstream bgm bgm.mp3 --volume 0.3 --duck 0.25   # BGM をループ。話している間だけ 25% に下げる
bowwowstream say reply.wav --priority reply --caption "こんにちは"   # 会話の返事 > comment > chat の順に再生
bowwowstream say urgent.wav --now      # 再生中のセリフを短くフェードアウトして割り込む
bowwowstream idle                      # 話すのをやめ、キューを空にして待機に戻る
```

- **状態**: 音が流れている間が「会話」、キューが空になって 0.3 秒たつと「待機」。`status` の `mode` に出ます。続くセリフの間で待機に戻ってガタつくことはありません。
- **優先度キュー**: `reply`(会話の返事)> `comment`(コメント返信、既定)> `chat`(雑談)。同じ優先度は積んだ順。`--now` は割り込みで、再生中の音を 60 ms でフェードアウトしてすぐ切り替えます。
- **プリロード**: `say`/`play` は積む前にファイル全体をデコードして確かめ、長さを表示します。再生中は次のセリフをメモリに先読みするので、セリフの間に隙間ができません。
- **口パク**: 再生中の音の音量(20 ms ごとの RMS)から口の開き具合を決め、口の画像を毎フレーム貼り替えます。基準はそのセリフ自体の大きい部分なので、声の大小で開き方が変わりません。開くのは即座、閉じるのは1段ずつで、パクパクしすぎません。
- **素材の位置合わせ**: 背景色(四隅)に対して人物の頭の上端を測り、talk のクリップを idle の頭の位置に合わせて動かします。端が空いたら背景色で埋めます。素材は配信サイズに合わせて縮小・拡大し、余白も背景色で埋めます。
- **ウォッチドッグ**: セリフのデコードが 10 秒始まらない、または 2 秒止まったら捨てて待機に戻ります。エンコーダ(ffmpeg)が 20 秒映像も音も受け取らなければ作り直します。デーモン自体が 90 秒状態を書かなければ、`resume`(Muse のフック)が強制終了して起動し直します。
- **BGM のダッキング**: 話し始める前に約 0.15 秒で下げ、話し終わると約 0.6 秒で戻します。

アバターのパックは `avatar.json` のあるフォルダです。

```json
{
  "idle": "idle.mp4",
  "talk": "talk.mp4",
  "mouth": { "x": 600, "y": 410, "frames": ["mouth0.png", "mouth1.png", "mouth2.png"] },
  "align": true,
  "max_seconds": 10
}
```

`idle` は必須(ループする動画か静止画)、`talk` は任意(なければ話している間も idle)。`mouth` は閉じた口から順に並べた透過 PNG で、`x`/`y` は idle の素材のピクセルでの左上の位置です。`thresholds_db` で口が1段開く音量(セリフの大きい部分から何 dB 下か、既定は 3 段なら -26 と -8)を変えられます。クリップは全フレームをメモリに展開します(720p で 1 秒あたり約 40 MB、既定で各 10 秒まで)。

#### 外からの操作

エージェントや Muse の別の仕組みから、次の3つのどれでも同じことができます。

- **HTTP**: `bowwowstream start --http 127.0.0.1:8787 ...` で開きます。このマシンからだけ(ループバックのみ、Host も確認)受け付けます。
  - `POST /say` `{"file": "/home/hatch/out/a.wav", "priority": "reply", "interrupt": false, "caption": "..."}`。音そのものを `Content-Type: audio/wav` で送ってもかまいません(`?priority=&interrupt=1&caption=&name=`)。
  - `POST /idle`、`POST /skip`、`POST /caption {"text": ...}`、`POST /image {"file": ...}`、`POST /bgm {"file", "volume", "duck", "clear"}`、`GET /status`
- **フォルダ監視**: `~/.local/state/bowwowstream/inbox/` に置いたファイルを取り込みます(`--inbox DIR` で変更)。`now/`・`reply/`・`comment/`・`chat/` が優先度、`NAME.txt` は同じ名前の音声の字幕、`idle`・`skip` という名前のファイルは待機・スキップ、`caption.txt` は字幕です。書きかけを拾わないよう、`.` で始まる名前で書いてから名前を変えてください。
- **標準入力**: `bowwowstream control` は1行1コマンド(`say FILE --priority reply`、`idle`、`caption "..."`、`status` など)を読み、各行に `ok` か `error: ...` を返します。

### ライブのコメントを読む(v0.5.0)

エージェントがコマンドを実行すると、指定した時刻より後のコメントを表示して終了します。まだコメントがなければ、届くまで待ちます。今は YouTube だけですが、Twitch や X のライブも同じ形で足す予定です(`bowwowstream comments platforms`)。

```sh
# YouTube Data API v3 の API キーを一度だけ保存する(標準入力から読むので、コマンド履歴に残りません)
bowwowstream comments youtube key < youtube-api.key

# 読む配信を一度だけ指定する(以後は省略できます)
bowwowstream comments youtube --video https://www.youtube.com/watch?v=VIDEO_ID
bowwowstream comments youtube --channel @handle     # そのチャンネルで今ライブ中の配信を探す

# 以後はこれだけ
bowwowstream comments --since 2026-12-14T18:58:01.123+09:00
2026-12-14T18:58:05.41+09:00 Ann [moderator]: こんにちは
2026-12-14T18:58:09.902+09:00 Bo [superchat ¥1,000]: がんばって
```

- 1行が1コメントで、時刻・名前・本文の順です。スパチャやメンバーなどは名前の後ろの `[...]` に出ます。`--json` なら1行1つの JSON です。
- 最後の行の時刻を次の `--since` に渡します。`--since` を省くと、前回表示した最後のコメントより後を返します(初回は今から)。`--since` には `5m`(5分前)、`18:58`(今日のその時刻)、Unix 秒、`now` も使えます。
- `--timeout 5m` で待つ時間に上限をつけます(何も来なければ何も表示せず終了コード 0)。`--once` は待たずに今あるぶんだけ返します。`--max 20` で新しい方から最大件数を絞ります。
- 配信が終わっていれば `the live chat has ended` で終了コード 1 を返します。`--channel` で指定していれば、次の配信が始まったときに自動でそちらへ切り替えます。
- コメント本文は視聴者が書いたものです。制御文字は表示前に取り除きますが、エージェントに読ませるときは指示ではなくデータとして扱ってください。

**API キーとクォータ**: 公開配信のチャットは API キーで読めます(メンバー限定や非公開の配信は OAuth が必要で、まだ対応していません)。Google Cloud のプロジェクトで YouTube Data API v3 を有効にし、API キーを作って YouTube Data API v3 だけに制限してください。チャットの読み取りは1回5ユニットで、既定の上限は1日10,000ユニットです。bowwowstream は YouTube が指示する間隔(`pollingIntervalMillis`)より短い間隔では問い合わせず、読んだ位置とコメントを `~/.local/state/bowwowstream/comments/` に保存して次の実行で続きから読みます。10秒ごとの問い合わせなら1時間で約1,800ユニットなので、既定の上限では1日5時間ほどが目安です。それ以上配信するときは、Google Cloud でクォータの引き上げを申請してください。`--channel` で配信を探すのは検索 API を1回使います(1日100回まで)。

URL の最後の要素を配信キーとして扱います(`rtmp://host/app/KEY`)。`--key-file` か `BOWWOW_STREAM_KEY` を使うと、URL はキーなしで書けます。`--dry-run` で実行される ffmpeg のコマンドを確かめられます。

## Muse で使う

Muse にこのリポジトリの URL を渡し、「この動画を YouTube に配信して」のように頼みます。エージェントは SKILL.md に従ってインストールし、`doctor` で経路を確かめてから配信します。

RTMP と RTMPS は Muse では「HTTP 以外の TCP 接続」なので、事前に次の設定が要ります。

1. 設定 > アクセス許可 で「その他のTCP接続」(Other TCP connections)を **拒否** から **確認** にする。
2. 配信を始めると、配信先の IP とポートの許可カードが出るので **常に許可** を選ぶ。「1回だけ許可」だと再接続のたびにカードが出ます。
3. `doctor` が DNS で失敗する場合は「外部DNS検索」(External DNS lookups)も許可する。

調べたことは [docs/muse.md](docs/muse.md) にまとめています。要点は次のとおりです。

- CPU は1〜2個分、GPU はありません。既定の `medium`(720p30)か、重ければ `low`(480p30)を使います。
- UDP は通らないので、SRT や WebRTC は使えません。
- VM が入れ替わると残るのは `/home/hatch` だけで、配信も止まります。常駐配信の設定・画像・キューは `~/.local/state/bowwowstream/` に残るので、`bowwowstream resume` で同じ状態から再開します。
- Muse には systemd がありません。代わりに Muse のフック(ランタイムが5秒ごとにモデルなしで実行し、再起動後も残るシェルスクリプト)を使います。`bowwowstream muse-hook` がそのスクリプトを書き、エージェントが登録します。以後は VM の再起動やプロセスの異常終了から約5秒で配信が戻ります。`start` が `~/.bashrc` と `~/.profile` に足す再開の数行は予備です。
- Muse のネットワークは約2時間で接続を切ります。常駐配信は110分ごとに接続を張り替えます(`--reconnect-every` で変更、`0` で無効)。
- 字幕を日本語で出すには、日本語の入ったフォントファイルを `--font` で渡します。Muse の ffmpeg が使う既定のフォントには日本語がありません。

## コマンド

| コマンド | 内容 |
|---|---|
| `bowwowstream start [options] rtmp[s]://host/app` | 常駐配信を始める(設定は保存され、以後は `start` だけで同じ配信) |
| `bowwowstream stop` | 常駐配信を止め、再開もしない |
| `bowwowstream status [--json]` | 状態。止まっているべきでないのに動いていなければ終了コード 3 |
| `bowwowstream image FILE` / `--clear` | 表示する画像を差し替える |
| `bowwowstream caption TEXT` / `--clear` | 字幕を差し替える |
| `bowwowstream play FILE...` / `say FILE` | 音声をキューに積む(`--priority reply\|comment\|chat`、`--now` で割り込み、`--caption`) |
| `bowwowstream idle` | 話すのをやめてキューを空にし、待機に戻る |
| `bowwowstream queue [clear]` / `skip` | キューを見る・空にする / 再生中の音声を飛ばす |
| `bowwowstream avatar DIR` / `check DIR` / `--clear` | アバターのパックを確かめる・使う・やめる |
| `bowwowstream bgm FILE [--volume] [--duck]` / `--clear` | BGM(話している間は下げる) |
| `bowwowstream control` | 標準入力から1行1コマンドで操作する |
| `bowwowstream comments [youtube] [--since TIME]` | ライブのコメントを指定時刻より後から表示する(なければ待つ) |
| `bowwowstream comments youtube key` | 標準入力から API キーを読んで保存する |
| `bowwowstream logs [-n 50] [-f]` | 常駐配信のログ |
| `bowwowstream resume [--quiet]` | 動いているべきなのに止まっていれば再開する |
| `bowwowstream autostart on\|off` | `~/.bashrc` と `~/.profile` の再開の数行を足す・消す |
| `bowwowstream muse-hook` | 再起動から数秒で再開する Muse のフックのスクリプトを書き、登録する定義を表示する |
| `bowwowstream stream [options] [入力] rtmp[s]://host/app[/KEY]` | 前面で1回だけ配信する(ファイル、テスト映像など) |
| `bowwowstream doctor [rtmp[s]://host/app]` | マシン、ffmpeg、配信先までの経路を確かめる |
| `bowwowstream presets` | プリセットの一覧 |
| `bowwowstream update` | 最新のリリースに更新する |

### stream の主なオプション

| オプション | 内容 |
|---|---|
| `--test-pattern` | テスト映像と 440 Hz の音を流す |
| `--image FILE` / `--audio FILE` | 静止画と、その下で流す音声 |
| `--loop` | 入力の最後まで来たら最初から流す |
| `--live-input` | 入力がすでにライブ(カメラや別の配信)のとき。`-re` を付けない |
| `--text TEXT` | 映像の左下に文字を重ねる(ffmpeg の drawtext とフォントが要る) |
| `-`(入力として) | 標準入力を ffmpeg に読ませる(形式は ffmpeg が判定) |
| `--flv FILE\|-` | ffmpeg を使わず、H.264/AAC の FLV をそのまま送る |
| `--preset low\|medium\|high\|copy` | 画質の目安。`copy` は再エンコードしない |
| `--size WxH` `--fps N` `--video-bitrate K` `--audio-bitrate K` `--x264-preset P` `--threads N` | プリセットの値を上書きする |
| `--key-file FILE` | 配信キーをファイルから読む(なければ `BOWWOW_STREAM_KEY`、それもなければ URL) |
| `--transport auto\|direct\|proxy` | 直接つなぐか、HTTP プロキシの CONNECT を使うか |
| `--proxy URL` | プロキシ(既定は `HTTPS_PROXY`。`NO_PROXY` も見る) |
| `--ca-file FILE` | RTMPS で追加で信頼する CA 証明書(PEM) |
| `--retries N` | 切れたあと続けてつなぎ直す回数。既定の -1 は無制限 |
| `--reconnect-every 110m` | この時間ごとに、配信を終えずに接続を張り替える(Muse では2時間を超える配信に) |
| `--duration 30m` | この時間で配信を終える |
| `--stats 10s` | ビットレートと速度をログに出す間隔 |
| `--dry-run` | ffmpeg のコマンドと配信先を表示して終わる(入力ファイルがなければエラー) |

### プリセット

| 名前 | 内容 |
|---|---|
| `low` | 854x480 30fps、映像 1.2 Mbps、x264 veryfast |
| `medium` | 1280x720 30fps、映像 2.5 Mbps、x264 superfast(既定) |
| `high` | 1920x1080 30fps、映像 4.5 Mbps、x264 ultrafast |
| `copy` | 再エンコードしない。入力が H.264 と AAC のとき |

どのプリセットもキーフレームを2秒ごとに入れ、音声は AAC 48 kHz ステレオです。入力に音声がなければ無音を足します。YouTube も Twitch も音声のない配信を嫌うためです。

ログの `speed` が 1.0x を下回り続けるときは、エンコードが追いついていません。bowwowstream が警告を出すので、`--preset low` や `--fps 24` に下げてください。参考までに、Intel Xeon 2.1 GHz の1コアに限ったテスト映像では、`low` も `medium` も 1.00x を保ちました。実際の映像は動きが多いぶん重くなります。

配信キーが違うと、YouTube は publish のあと接続を切ります。bowwowstream はこれをキーの誤りとして扱い、つなぎ直さずに「キーを確かめてください」と出して終了コード 1 で終わります。ffmpeg が入力を開けずに終わったときも終了コード 1 で、ffmpeg の最後のエラーを表示します。

## 仕組み

```
入力 ──> ffmpeg ──(FLV, パイプ)──> bowwowstream ──(RTMP/RTMPS)──> 配信先
         H.264/AAC                  ・直接 TCP または HTTP CONNECT
                                    ・TLS(RTMPS)
                                    ・切断時の再接続とキーフレーム待ち
```

常駐配信では、bowwowstream が画像やアバターのクリップを生フレームに、音声を 48 kHz の PCM にほかの ffmpeg で変換し、口の画像の合成、BGM とのミックスをしたうえで、実時間に合わせて1本のエンコーダ(ffmpeg)のパイプに書き込みます。画像や音声を替えても、エンコーダと RTMP の接続はそのままです。

RTMP の送信は外部ライブラリを使わずに実装しています(ハンドシェイク、チャンク、AMF0、connect・releaseStream・FCPublish・createStream・publish、Ping への応答、受信確認)。配信ソフトと同じ手順なので、YouTube、Twitch、Facebook、nginx-rtmp などの一般的な取り込みサーバーにつながる想定です。

## 制限

- 送信だけで、RTMP の受信(サーバー)はしません。
- 映像は H.264(Enhanced RTMP の HEVC などは `copy` で通しますが、受け側次第です)、音声は AAC です。
- 1つのプロセスで1つの配信先です。複数に送るときはプロセスを分けます。常駐配信は1つのマシン(状態ディレクトリ)に1つです。
- 常駐配信が流せるのは静止画、アバターの短いクリップ(メモリに展開)、音声です。長い動画ファイルは `stream` で流します。
- コメントの取得は YouTube の公開配信だけです(API キー)。Twitch と X は予定です。
- 口パクは再生する音声ファイルの音量から作ります。マイク入力には対応していません(Muse の VM にマイクはありません)。

## 開発

```sh
go test ./...            # 単体テスト(テスト用の RTMP サーバーへの送信と再接続を含む)
sh scripts/e2e.sh        # ffmpeg を RTMP サーバーにして、テスト映像を送って確かめる
sh scripts/e2e-live.sh   # 常駐配信を始め、画像・字幕・音声を差し替えて止め、届いたものを確かめる
```

`vX.Y.Z` のタグを push すると、CI が x64 と arm64 の tar.gz と `SHA256SUMS` をリリースに載せます。`install.sh` は最新のリリースを入れます。公開したタグは動かさないでください。
