# Local code signing on macOS

## English

Enable local signing once as the macOS account that owns the installation. A paid developer account is unnecessary. Use a current installer and keep the same launcher directory for subsequent installs and upgrades.

```sh
sh ./install.sh --macos-local-sign
sh ./install.sh --from-source --macos-local-sign
bash packaging/go/install.sh "$VERSION" "$MANIFEST_SHA" "$BUNDLE" "$NEW_PREFIX" \
  --activate "$HOME/.local/bin" --macos-local-sign
```

Choose one command. Use a trusted checkout for releases whose bundled activator predates this feature. Keep the original user keychain unlocked during installation. macOS may ask for approval to store or retrieve the ATO password.

The installer creates a ten-year self-signed certificate. It imports the key as non-extractable into a dedicated keychain with access for `/usr/bin/codesign`, then deletes the temporary PEM. The installer configures code signing only in that new keychain. It stores a random unlock password as a generic password in the existing user keychain under `io.github.aias00.ato.signing`, keyed by the certificate SHA-256. The installer can retrieve this item using `/usr/bin/security` as the same user. Protect the account and run only trusted installation scripts. No developer subscription or change to system trust is needed.

LaunchAgents should use the absolute paths of `ato` and `ato-webhook` in that directory. Their identifiers are `io.github.aias00.ato` and `io.github.aias00.ato-webhook`. macOS may ask for removable-volume access on the first service run under the signed identity. Grant access for the appropriate launcher if needed, then validate a project on the volume through the service. Future prompts depend on macOS and its privacy settings.

Back up both private files next to the launchers, `.ato-macos-local-sign` (fingerprints and user keychain path) and `.ato-macos-local-sign.keychain-db`, together with the matching user keychain item. Keep the two files owned by the installing account with mode `0600`. The encrypted login keychain may have mode `0644`. No file or parent directory may be writable by another account. The installer locks the dedicated keychain after signing.

If signing fails, restore the matching original files and password item and retry with the user keychain unlocked. An interrupted enrollment may leave a dedicated keychain without its record. Preserve it and inspect the upgrade lock before retrying. Do not delete the record to rotate a key. If the key is irrecoverable or the certificate expires, enroll in a new private directory, plan a service handover and expect a new volume prompt.

For rollback, verify that the older version can use the current data and use a **current activator** with both verified binaries from the older release. It reads the existing record, signs fresh staging copies and replaces the stable launchers. Keep the upstream files and manifest as rollback inputs.

```sh
bash packaging/go/activate.sh "$OLD_PREFIX/ato-go" "$OLD_PREFIX/ato-webhook" "$HOME/.local/bin"
```

Older activators predate local signing and can overwrite the signed launchers. When an older downloaded bundle lacks signing support, run the installer from a current checkout or verify and activate the older bundle with the current offline installer. Linux rejects the explicit signing option.

## 中文

以拥有安装目录的 macOS 登录用户选择以下任一方式首次启用。无需付费开发者账号。之后在同一个启动目录普通升级即可复用原身份。

```sh
sh ./install.sh --macos-local-sign
sh ./install.sh --from-source --macos-local-sign
bash packaging/go/install.sh "$VERSION" "$MANIFEST_SHA" "$BUNDLE" "$NEW_PREFIX" \
  --activate "$HOME/.local/bin" --macos-local-sign
```

对于尚未包含新激活器的发行包，请从当前可信仓库运行安装命令。安装期间保持原用户钥匙串已解锁。macOS 可能提示确认保存或读取 ATO 的密码。

安装器创建有效期十年的本机自签名证书，把私钥以不可导出方式导入新建的专用钥匙串，允许 `/usr/bin/codesign` 使用，随后删除临时私钥 PEM。签名所需的访问设置只应用于这个新钥匙串。安装器在现有用户钥匙串中保存一个随机解锁密码，服务名为 `io.github.aias00.ato.signing`，账户名为证书 SHA-256。当前用户可通过 `/usr/bin/security` 读取这项密码，请保护好本机账户，只运行来源可信的安装脚本。无需修改系统信任。

LaunchAgent 使用目录内 `ato` 和 `ato-webhook` 的固定绝对路径，分别对应标识 `io.github.aias00.ato` 和 `io.github.aias00.ato-webhook`。首次以新身份运行时，macOS 可能请求访问可移动宗卷。在系统提示中确认并授权对应入口，再通过服务验证外置卷上的项目。后续是否再次提示取决于系统版本和隐私设置。

请一并备份启动目录中的 `.ato-macos-local-sign`（证书指纹和用户钥匙串路径）、`.ato-macos-local-sign.keychain-db` 和用户钥匙串中对应的密码项。前两个文件应由安装用户拥有，权限为 `0600`。加密的用户登录钥匙串可保留系统的 `0644` 权限。文件与父目录不得允许其他账户写入。签名后安装器会锁定专用钥匙串。

签名或验证失败会在排空前停止。请恢复原文件和对应的密码项，解锁原用户钥匙串后重试。首次登记中断可能留下缺少配套记录的专用钥匙串，请保留现场并检查升级锁。不要删除记录来换证。原密钥无法恢复或证书到期时，在新的私有目录重新登记，安排服务切换，并准备重新给外置卷授权。

回退前核实旧版可使用当前数据。使用**当前激活器**和已核验的旧版二进制，按上方英文回退命令切换。激活器复用原身份，只对暂存副本签名。保留上游二进制和清单。旧版本附带的激活器早于该功能，直接运行可能覆盖已签名入口。下载旧包时从当前可信 checkout 运行安装器，也可用当前离线安装器核验并切换。Linux 显式指定此选项会报错。
