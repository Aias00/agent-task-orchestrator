# C01 合成合同向量

`vectors.json` 的 `input` 是待解析原文。保留前导空白、数值词法和重复键。 `input_hex` 表示原始字节。长度上限向量以 `prefix + repeat * repeat_count + suffix` 构造。 `expected_utf8` 解码为字符串后按 UTF-8 取字节，末尾不加换行。比较 canonical bytes，再独立计算该预期字节的 SHA-256 并比较 Go 摘要。 `digest_only` 支持合法摘要根为数组的路径，严格入口继续要求对象。拒绝向量比较稳定错误码。

`reference_vectors.py` 在行为验收获准后以隔离的 v2.4.0 源码根作为唯一参数运行，使用该版本的 strict/canonical/hash 作为对照，输出成功向量的摘要 JSON。文件只含合成数据，路径、对象 ID 和命令 argv 均为虚构。摘要输入例只冻结拼装后的边界字节，端到端重放仍需 core/storage 创建独立仓库及历史回执夹具。手写 `expected_utf8` 便于区分字节迁移缺陷和期望生成器缺陷。扩充时应记录 Python 源码函数、输入前置条件及版本，保留预期更改历史。

本轮只交付向量与参考源码，行为和摘要对照未运行。
