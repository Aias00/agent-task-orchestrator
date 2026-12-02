# C01 合成合同向量

`vectors.json` 的 `input` 是待解析原文。保留前导空白、数值词法和重复键。 `input_hex` 表示原始字节。长度上限向量以 `prefix + repeat * repeat_count + suffix` 构造。 `expected_utf8` 解码为字符串后按 UTF-8 取字节，末尾不加换行。比较 canonical bytes，再独立计算该预期字节的 SHA-256 并比较 Go 摘要。 `digest_only` 支持合法摘要根为数组的路径，严格入口继续要求对象。拒绝向量比较稳定错误码。

向量来自已归档的 v2.4.0，Go 回归测试直接使用冻结的预期值。
