# Muse の環境で配信するための調査メモ

2026年12月12日時点で公開されている記事と、Muse 上で動かすことを前提にしたリポジトリの記述をまとめたものです。Meta が仕様として公開している値ではなく、利用者が観測した値を含みます。実機での確認はまだで、`bowwowstream doctor` を Muse の VM で動かして確かめる前提です。

## わかっていること

| 項目 | 内容 | 出典 |
|---|---|---|
| OS | Ubuntu 24.04.5 LTS、カーネル 7.0、x86_64 | [1] [2] |
| 隔離 | Cloud Hypervisor の VM の中の `systemd-nspawn` コンテナ。コード実行もファイル操作もこの中 | [1] [3] [4] |
| CPU | AMD EPYC 9D25(Turin)。`nproc` は 2 または 4。irodori-cpu の作者は「4 vCPU だが使えるのは1.5個分ほど」と書いている | [1] [2] [3] [5] |
| メモリ | 約 7.7 GiB、スワップなし | [1] [3] |
| GPU | なし(推論は VM の外で動く) | [2] [3] |
| 入っているもの | Python 3.12(`python` コマンドはない)、Node.js 24(npm はない)、git 2.43、**FFmpeg 8.1** | [1] |
| 入っていないもの | Chromium/Firefox、sshd。apt はプロキシ越しに失敗し、パッケージは限られる | [1] [6] |
| 永続化 | VM は入れ替わることがあり、残るのはホームディレクトリ(`/home/hatch`)だけ。使える systemd はない | [5] [6] |
| フック | エージェントのランタイムが保存するフック(シェルスクリプト)は再起動後も残り、数秒ごとにモデルなしで実行される。スクリプトは `source "$HATCH_HOOK_RUNTIME"` し、`silent` か `wake` で終える。定義は `~/hooks/definitions/` | [6] |
| 長い接続 | VM の外へ出るプロキシが約2時間で接続を切る(利用者の観測) | — |
| HTTP/HTTPS | VM の外のフォワードプロキシと「Sentinel」を通る。Sentinel は宛先の IP・ポートに加え、ホスト名や HTTP の中身まで見て、許可・拒否・確認を決める | [4] |
| HTTP 以外の TCP | 既定では拒否。設定 > アクセス許可 の「その他のTCP接続」(Other TCP connections)を Deny から Ask にすると、宛先の IP とポートごとに許可カードが出る | [1] [6] [7] |
| DNS | 外部の DNS 問い合わせも「External DNS lookups」で許可が要る | [6] |
| UDP | VM のゲートウェイは UDP を通さない | [6] |
| 秘密情報 | 認証情報は VM 内の `hatch-authd` が持ち、コードには代理トークンが見える。Sentinel が通信の出口で本物に差し替える(HTTP の場合) | [4] |

## 配信ツールの設計への影響

- **RTMP(1935番)と RTMPS(443番)はどちらも「HTTP 以外の TCP」です。** Sentinel が HTTP として中身を読むので、RTMPS を HTTPS のプロキシに流しても通る保証はありません。確実なのは「その他のTCP接続」を Ask にして、配信先の IP:ポートを許可する方法です。許可カードは IP とポートごとなので、「常に許可」を選ばないと再接続のたびに確認が出ます。
- **SRT や WebRTC(UDP)は使えません。** RTMP/RTMPS を選ぶ理由です。
- **配信キーは Sentinel の差し替えの対象外と考えるべきです。** RTMP の中身は HTTP ではないので、本物のキーをファイルで持つ必要があります。`/home/hatch` に 600 で置きます。
- **CPU は1〜2個分です。** 720p30 を x264 の superfast で、または 480p30 を veryfast で、が上限の目安です。GPU エンコードはできません。
- **AVX-512 は x264 が自動で使います。** Turin(Zen 5)は AVX-512 に対応しています。x264 は実行時に CPU を調べて使うので、bowwowstream 側で指定することはありません。AVX-512 のある Xeon で測ると、AVX2 だけに制限した場合より約 4% 速い程度でした。VM がゲストに AVX-512 を見せているか、Muse の ffmpeg の x264 が使っているかは、`bowwowstream doctor` の「SIMD the VM shows」と「x264 uses」の行で確かめられます。
- **ffmpeg はあります。** 一から作る必要があるのは送信側だけで、エンコードは ffmpeg に任せられます。ffmpeg 自身の RTMP 実装は HTTP プロキシを使えず、切断後の再接続もしないので、送信は bowwowstream が受け持ちます。
- **配布は静的バイナリにします。** apt も npm も当てにできず、glibc の版にも依存しないようにするためです。
- **常駐は自前でし、フックで立て直します。** systemd がなく、VM は入れ替わります。`bowwowstream start` は `setsid` で切り離したデーモンを起動し、設定・画像・字幕・音声キュー・ログを `~/.local/state/bowwowstream/` に置きます。`bowwowstream muse-hook` が書くフックのスクリプトは5秒ごとに `bowwowstream resume` を実行するので、VM の再起動やデーモンの異常終了から約5秒で同じ状態に戻ります。`~/.bashrc` と `~/.profile` の再開の数行は、フックを登録できないときの予備です。
- **2時間の切断に備えます。** 書き込みが15秒進まなければ切れたとみなしてつなぎ直します(TCP_USER_TIMEOUT も30秒)。常駐配信は110分ごとに、キーフレームで、配信を終える命令を送らずに接続を張り替えます。一度配信できたキーなら、のちにサーバーが拒否しても止めずに再試行します。
- **アバターは CPU を使わない形で持ちます。** 待機・会話のクリップと口の画像は切り替え前に全フレームをデコードしてメモリに置くので、配信中にかかるのはコピーと口の合成だけです(メモリは 7.7 GiB あるので、720p で数秒のループなら余裕があります)。BGM だけはループでデコードし続けますが、音声なので軽いです。
- **外からの操作はこの VM の中だけで受けます。** HTTP の口はループバックにしか開かず、Host も確かめます。Muse の別のツールがファイルしか書けない場合に備えて、フォルダ監視(inbox)も用意しています。
- **コメントは HTTPS で読みます。** YouTube Data API v3 への HTTPS なので、Muse のプロキシをそのまま通ります(RTMP のような「その他のTCP接続」の許可は要りません)。API キーはヘッダー(`X-Goog-Api-Key`)で送り、URL やログには出しません。
- **字幕のフォント。** apt が使えないので、日本語のフォントは入れられないと考えます。日本語の字幕には、フォントファイルをホームに置いて `start --font` で渡します。

## まだわからないこと

- Sentinel が YouTube の API キーも代理トークンから差し替えてくれるか(差し替えるなら、キーを VM に置かずに済みます)。
- 「その他のTCP接続」で許可した接続が、Sentinel の中継で遅延や帯域制限を受けるか。長時間の配信で切られないか。
- 443番への TLS 接続が、HTTP 以外でも「Webサイト」の扱いで通るか、それとも「その他のTCP接続」の扱いになるか。
- フックから起動したデーモンが、スクリプトの終了やタイムアウトのあとも生き続けるか(`setsid` で切り離しており、muse-vm-hacks では tailscaled が同じ形で動いている)。
- 2時間の切断が、接続を閉じる形か、黙ってデータを捨てる形か。どちらでもつなぎ直すようにしてある。
- 既定のフォントに日本語が入っているか。
- 1.5 vCPU で、720p のエンコードとアバターの合成・BGM のデコードを同時にしたときに実時間に間に合うか(`status` の speed で確かめる。足りなければ `--preset low`)。
- `HTTPS_PROXY` のような環境変数が VM 内で設定されているか(透過プロキシなら不要)。

`bowwowstream doctor rtmps://配信先/app` はこれらを順に試し、通った経路を表示します。

## 出典

1. [Grok Bot、dots、MuseのVM構成を比較する(DevelopersIO)](https://dev.classmethod.jp/articles/shuntaka-agent-cloud-vm-survey/)
2. [Meta Muse runs agents on AMD EPYC Turin hosts with two cores and 8GB of memory(Tom's Hardware)](https://www.tomshardware.com/pc-components/cpus/meta-muse-runs-agents-on-amd-epyc-turin-hosts-with-two-cores-and-8gb-of-memory-ai-agent-can-pass-terminal-commands-to-ubuntu-host-system)
3. [Meta Muse cloud runtime observed resources(XenoSpectrum)](https://xenospectrum.com/en/meta-muse-cloud-runtime-observed-resources/)
4. [How We Built Safety Into Muse(Muse 公式ブログ)](https://muse.ai/blog/security-and-safety-for-ai-agents-our-approach-with-muse)
5. [nyosegawa/irodori-cpu](https://github.com/nyosegawa/irodori-cpu)
6. [dahjah/muse-vm-hacks](https://github.com/dahjah/muse-vm-hacks)
7. [LucasSwitz/musecraft](https://github.com/LucasSwitz/musecraft)
