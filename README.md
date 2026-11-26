# FlClash Proxy Pool

把 FlClash / Mihomo 的选择组作为内网混合代理提供给其他机器。支持 HTTP、HTTPS CONNECT、SOCKS4/4a 和 SOCKS5 TCP。所有入口都跳过不健康节点、子组以及 DIRECT 等内置出站。

| 默认端口 | 选点方式 |
| --- | --- |
| 18080 | 按选择组顺序轮转健康节点，需要至少两个可用节点 |
| 18081 | 选名称包含 `singaporeContains` 的第一个健康节点，默认匹配“新加坡” |
| 18082（可选） | 使用 `fixedNode` 指定的完整节点名，区分大小写 |

国家筛选以订阅的节点名称和内核上报的健康状态为准。服务在普通 HTTP 请求或新建 CONNECT / SOCKS 隧道时选点，已建立的隧道会继续使用原出口。多个节点可能共用公网 IP。

## Windows 使用

1. 从 [Releases](https://github.com/zccabb/fclash_proxy_pool/releases) 下载并解压 Windows AMD64 包。
2. 在 FlClash 当前配置的覆写脚本中加入 `flclash-override.js` 的监听配置，应用后确认本机 `127.0.0.1:17890` 在监听。已有这个专用入口的用户可以继续使用。原生 Mihomo 配置见 `mihomo-listener-snippet.yaml`。组名区分大小写，请把监听配置中的 `proxy` 和本服务的 `group` 都设成实际选择组名。
3. 首次安装将 `settings.example.json` 复制为 `settings.json`，填入控制接口的 `secret`。升级时先运行旧目录的 `stop.cmd`，解压新版到旧目录，再运行 `start.cmd`。包里只带示例配置，原有 `settings.json` 可直接沿用。
4. 双击 `start.cmd` 启动后台服务，双击 `stop.cmd` 关闭。启动和请求日志在 `logs/`。局域网入口免认证，请将 Windows 防火墙入站范围限定在受信任的内网。

客户端将代理地址设为服务器的局域网地址和所需端口。例如在 Windows 上通过轮转端口查询出口 IP，在命令中替换 `SERVER` 为服务器地址。

```powershell
curl.exe --proxy http://SERVER:18080 https://api.ipify.org
```

## 启用固定节点

在现有 `settings.json` 的 JSON 对象里加入这两个字段，然后用关闭、启动脚本重新加载配置。把示例名称替换为订阅中的完整节点名称。

```json
{
  "fixedListen": "0.0.0.0:18082",
  "fixedNode": "新加坡 01"
}
```

客户端通过 `SERVER:18082` 使用该节点。节点离线、改名或离开主选择组时，该端口的请求失败；恢复匹配后下一次请求即可使用。两项均省略或留空时只启动原有端口。三个入口共用主选择组时，请运行一个服务进程，以便它协调选点和建立连接。

## 命令行与构建

Go 程序从环境变量 `MIHOMO_SECRET` 读取控制接口密钥。启动脚本会从配置中为子进程设置该变量。设置好变量后可运行 `proxy-rotator-lan.exe -list -group Proxy` 查看可用节点，运行 `proxy-rotator-lan.exe -h` 查看全部参数。服务模式支持 `-fixed-listen` 和 `-fixed-node`，须配对使用。原有 `-request`、`-apply`、`-interval` 和 `-sg-*` 参数继续可用。

在 Windows AMD64 上运行 `go test ./...` 和 `.\build.ps1`，可在 `dist/` 取得可分发压缩包。测试使用本机模拟控制器和上游。
