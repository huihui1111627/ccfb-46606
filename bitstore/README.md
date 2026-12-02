# bitstore — 赛鸽紧凑位存储层

把每羽鸽子的大量标记和小计数打包进一段连续位串,以定长页文件落盘,
供协会各程序以库形式直接并发调用。

## 设计概览

```
bitops.go   位原语:MSB-first 存储、大/小端字段编解码、位镜像、符号扩展
field.go    整数加减与三种溢出策略(回绕/饱和/跳过),边界用 math/big 精确判定
types.go    公开类型、枚举、错误哨兵
batch.go    批量子操作引擎:顺序执行、越界补零、缺失鸽子语义、触达区间收集
persist.go  页内安置:原地覆盖 / 页尾扩展 / 跨页搬迁 / 整页回收
records.go  记录编解码、页缓存(LRU + 固定引用)、WAL 追加与提交
store.go    打开/创建、WAL 重放恢复、页扫描重建索引、键级条带锁
find.go     首零/首一搜索:负索引、字节/位单位、两种"无结尾"规则
stats.go    页面占用、记录清单、整体统计
```

### 磁盘布局

- `data.pgf`:定长页。页 0 是元数据页(magic、版本、页大小、最大位长、下一页号);
  页 1..N 是数据页,页头 16 字节(已用/存活/墓碑计数),其后线性摆放记录。
- 记录 = 9 字节头(墓碑标志、键长、有效位长、载荷字节长)+ 键 + 位串载荷。
- `data.wal`:预写日志,每帧是一页提交后的**完整镜像**(魔数+页号+长度+页内容+CRC64)。
  提交顺序固定为「日志追加并 fsync → 数据页写回并 fsync → 清空日志」。
  崩溃后打开存储时顺序重放:CRC 不符或截断的残帧就地截断,已落帧幂等重放。

### 并发模型

- 256 把键级条带锁(FNV 哈希取模):同一羽鸽子的操作串行,不同鸽子并行。
- `allocMu` 串行化页内选址,杜绝两个批次拿到同一页同一偏移。
- `commitMu` 串行化 WAL 与数据页写回,保证 fsync 顺序。
- 读路径 `pinPage` 固定缓存页;提交对缓存页**原地 copy**(不换底层数组),
  与读者手中的切片不构成数据竞争。`go test -race` 全程干净。

## 语义要点(对应需求)

1. **位串读写**:偏移超过当前位长自动补零扩展;超过 `MaxBits` 该子操作报
   `ErrMaxLength`(在 `OpResult.Err`,不影响同批其他子操作)。
2. **整数字段**:有符号宽 1..64,无符号宽 1..63。偏移按位给,或按字段宽度倍数给
   (`OffsetFieldWidth`,第 N 个同宽字段)。
3. **溢出三策略**:`OverflowWrap` 模 2^w 回绕、`OverflowSaturate` 截到上下限、
   `OverflowSkip` 本次不执行并返回 `ErrOverflow`。每个子操作各自指定。
4. **批量顺序执行**:后一个子操作看得见前一个的修改;每个子操作独立返回结果;
   某个子操作跳过不影响后续子操作。
5. **缺失鸽子**:位域读取按全零;加减先分配「刚好够长」的位串;位段部分越界时
   越界位按零读;变长放不下当前页时墓碑旧记录并搬迁到别的页,旧页全空则整页回收。
6. **位搜索**:`FindFirst` 支持首零/首一,起止范围按字节或按位,负数从末尾倒数;
   起点越界报 `ErrRange`。找零且不给结尾而现有位全 1 时,返回紧接末尾的补零位
   (`RanOffEnd=true`);给了结尾找不到、或找一找不到,返回 `Found=false`。
7. **两种位序**:大端把字段首位置当数值最高位,小端当最低位(字段内位镜像)。
   同一段位用两种位序读出的值各自成立,网页并排显示。

## 快速上手

```go
store, err := bitstore.Open("./pigeon-data", bitstore.Config{
    PageSize: 4096,
    MaxBits:  1 << 20,
})
if err != nil { return err }
defer store.Close()

// 一次批次放多个子操作,按顺序执行。
res, err := store.Batch("pigeon-0001", []bitstore.Op{
    {Type: bitstore.OpWrite, Width: 13, Value: 1234},            // 写 13 位无符号
    {Type: bitstore.OpAdd,   Width: 13, Value: 1,
     Policy: bitstore.OverflowSaturate},                          // 饱和加法
    {Type: bitstore.OpRead,  Width: 13, Endian: bitstore.LittleEndian}, // 小端读
    {Type: bitstore.OpWriteBit, Offset: 100, Value: 1},           // 自动补零扩展
})

// 位搜索:从末尾倒数第 16 位开始找第一个 1。
found, err := store.FindFirst("pigeon-0001", true, bitstore.FindRange{Start: -16})
```

## 测试

- `store_test.go` 各语义专项:宽度边界、最大长度、三策略、缺失鸽子、端序恒等、
  find 规则、跨页搬迁、WAL 重放(含残缺帧)、并发累加。
- `diff_test.go` 固定种子随机差分:200 羽 × 30000 次操作,每步与
  `refmodel_test.go` 的 `math/big` 逐位参照模型比对,中途多次重开存储验证恢复。
  覆盖 63/64 位宽、跨字节、超大偏移、三种溢出、缺失鸽子、跨页搬迁、负范围、两种位序。

```sh
go test ./...            # 全量
go test -race ./...      # 竞态
go test -cover ./bitstore
```
