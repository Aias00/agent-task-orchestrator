# Local code signing on macOS

## English

Enable local signing once as the macOS account that owns the installation. A paid developer account is unnecessary. Use a current installer and keep the same launcher directory for subsequent installs and upgrades.

```sh
sh ./install.sh --macos-local-sign
sh ./install.sh --from-source --macos-local-sign
bash packaging/go/install.sh "$VERSION" "$MANIFEST_SHA" "$BUNDLE" "$NEW_PREFIX" \
  --activate "$HOME/.local/bin" --macos-local-sign
```

Choose one installation command. The installer creates an ATO code-signing certificate and imports the non-extractable private key into the existing user default keychain with access for `/usr/bin/codesign`. Unlock that keychain and approve any macOS prompt for `codesign` to use the ATO key. The installer removes the temporary private PEM after import and saves the keychain path and certificate fingerprints in the private `.ato-macos-local-sign` record alongside the stable launchers.

LaunchAgents should use the absolute paths of `ato` and `ato-webhook` in that directory. Their identifiers are `io.github.aias00.ato` and `io.github.aias00.ato-webhook`. macOS may ask for removable-volume access on the first service run under the signed identity. Grant access for the appropriate launcher if needed, then validate a project on the volume through the service. Future prompts depend on macOS and its privacy settings.

Back up the signing record and preserve the original keychain through your account's protected backup process. The record and keychain must be regular files owned by the installing user with private permissions. If the installer is forcibly terminated during enrollment, treat any `identity.pem` left in `.ato-upgrade.lock` as sensitive when reconciling the lock. If the record or keychain is missing or damaged, restore the matching original before retrying. Check that the keychain is unlocked and that `codesign` can use the pinned certificate and key. The installer stops before draining if signing or verification fails. If the key is irrecoverable or the certificate has expired, schedule a deliberate re-enrollment and expect new volume authorization. Preserve the old record and launchers for recovery.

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

安装器在现有用户默认钥匙串导入自签名证书及不可导出的私钥，并将密钥使用授权限定为 `/usr/bin/codesign`。请解锁该钥匙串，并在 macOS 提示时允许 `codesign` 使用 ATO 密钥。导入后会删除临时私钥 PEM。与启动文件同目录的 `.ato-macos-local-sign` 是私有记录，保存钥匙串路径和证书指纹。

LaunchAgent 使用目录内 `ato` 和 `ato-webhook` 的固定绝对路径，分别对应标识 `io.github.aias00.ato` 和 `io.github.aias00.ato-webhook`。首次以新身份运行时，macOS 可能请求访问可移动宗卷。在系统提示中确认并授权对应入口，再通过服务验证外置卷上的项目。后续是否再次提示取决于系统版本和隐私设置。

备份签名记录，并通过受保护的账号备份保留原钥匙串。两者须为当前用户所有且权限私有的普通文件。首次登记被强制终止后，若 `.ato-upgrade.lock` 留有 `identity.pem`，清理升级锁时将其按私钥处理。记录、证书或私钥缺失或损坏时，先恢复原文件和匹配的身份，再检查钥匙串已解锁且 `codesign` 可以使用密钥。签名或校验失败会在排空前停止。若原私钥无法恢复或证书到期，需安排明确的身份重新登记，保留原记录和启动文件用于恢复，并准备重新给外置卷授权。

回退前核实旧版可使用当前数据。使用**当前激活器**和已核验的旧版二进制，按上方英文回退命令切换。激活器复用原身份，只对暂存副本签名。保留上游二进制和清单。旧版本附带的激活器早于该功能，直接运行可能覆盖已签名入口。下载旧包时从当前可信 checkout 运行安装器，也可用当前离线安装器核验并切换。Linux 显式指定此选项会报错。
