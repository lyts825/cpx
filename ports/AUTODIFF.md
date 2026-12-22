# 自动求导

给定一个标量函数和一组参数，`cpx/autodiff` 可以一次算出函数值和每个参数的一阶偏导数。只想让[投影梯度法或 Adam](OPTIMIZE.md#gradient) 寻找最优参数时，直接把同一个函数传给求解器即可。

## 从一个二元函数开始

在 cpx 3.0.0-dev.19 工程目录运行 `cpx add cpx/autodiff --offline`。已添加 `optimize 0.3.0` 或 `algorithms 0.6.0` 的工程可以直接包含 `<cpx/autodiff.hpp>`。

下面计算 (x − 2)² + (y + 1)² 在 (5, 1) 处的值和梯度。

```cpp
#include <cpx/autodiff.hpp>
#include <iostream>

int main() {
    namespace ad = cpx::autodiff;
    auto loss = [](const auto& p) {
        const auto a = p[0] - 2;
        const auto b = p[1] + 1;
        return a * a + b * b;
    };
    auto r = ad::value_and_gradient({5, 1}, loss);
    if (!r) return 1;
    std::cout << r->value << ' ' << r->gradient[0] << ' ' << r->gradient[1] << '\n';
}
```

输出 `13 6 4`。前两项平方分别为 9 和 4，对 x 和 y 的偏导分别为 2(x − 2) = 6 和 2(y + 1) = 4。`gradient[i]` 始终对应输入的第 i 个坐标，包括没有出现在函数中的坐标，后者的偏导为 0。

## 怎样选择接口

下表用 `ad` 表示 `cpx::autodiff`。`point` 是 `std::vector<double>`。所有接口都返回 `cpx::result<T>`，先检查是否成功，再读取表中的结果。

| 任务 | 调用 | 成功时得到的结果 |
| --- | --- | --- |
| 一元函数的导数 | `ad::derivative(x, f)` | `double`，即 f′(x) |
| 维数小且编译时已知 | `ad::forward_gradient<N>(x, f)` | `fixed_gradient<N>`，含 `value` 和长度为 N 的 `std::array<double, N> gradient` |
| 运行时才知道维数 | `ad::value_and_gradient(x, f, max_nodes)` | `value_gradient`，含 `double value` 和 `point gradient`。末项可省略 |
| 多次计算，复用工作区 `w` | `w.evaluate(x, f)` | 与 `value_and_gradient` 相同 |
| 同时复用输出向量 `g` | `w.evaluate(x, f, g)` | 返回 `double` 函数值，成功时把梯度写入 `g` |
| 按维数选择模式 | `w.evaluate_adaptive(x, f, g)` | 返回函数值并写入梯度，选择规则与优化器相同 |

### 一元导数和固定维数的梯度

前向模式给每个输入设置一个单位向量，按计算顺序传播各个偏导。下面先计算 log(1 + x) 在 x = 1 处的导数，再计算 exp(x) + xy + y² 在 (0, 3) 处的值和梯度。输出两行，分别为 `0.5` 和 `10 4 6`。

```cpp
#include <cpx/autodiff.hpp>
#include <cmath>
#include <iostream>

int main() {
    namespace ad = cpx::autodiff;
    auto d = ad::derivative(1.0, [](auto x) { return ad::log1p(x); });
    auto r = ad::forward_gradient<2>({0, 3}, [](const auto& p) {
        using std::exp;
        return exp(p[0]) + p[0] * p[1] + p[1] * p[1];
    });
    if (!d || !r) return 1;
    std::cout << *d << '\n'
              << r->value << ' ' << r->gradient[0] << ' ' << r->gradient[1] << '\n';
}
```

`forward_gradient<N>` 接受 `std::array<double, N>`，N 必须为正。回调收到 `std::array<ad::dual<N>, N>` 的只读引用。库用定长数组保存输入和梯度，无需动态分配。每个中间变量携带 N 个偏导，单是 N 个输入就要保存 N² 个分量，维数较大时建议用反向模式。

<a id="workspace"></a>

### 重复求导时复用内存

反向模式执行一次目标函数，依次记录运算的输入下标和局部偏导，再从返回值出发逆序累加梯度。若同一个变量参与两次乘法运算，两个位置的贡献都会累加。下面反复计算各坐标的平方和，输出 `5 2 4` 和 `25 6 8`。

```cpp
#include <cpx/autodiff.hpp>
#include <iostream>

int main() {
    namespace ad = cpx::autodiff;
    ad::workspace w;
    ad::point g;
    auto sum_squares = [](const ad::variables& p) {
        ad::var total = 0;
        for (const auto& v : p) total += v * v;
        return total;
    };
    for (const ad::point& x : {ad::point{1, 2}, ad::point{3, 4}}) {
        auto y = w.evaluate(x, sum_squares, g);
        if (!y) return 1;
        std::cout << *y << ' ' << g[0] << ' ' << g[1] << '\n';
    }
}
```

对于 N 个输入和 M 个记录的运算，反向模式的记录空间和反传工作量均为 O(N + M)。每次按当前分支重建记录，复用输入、运算表和梯度表的容量。固定规模下，缓冲区容量足够后，三参数的 `evaluate` 不再为这些数组分配内存。回调自身的分配由调用方控制。

- `ad::workspace w(max_nodes)` 和 `value_and_gradient` 默认允许 1,000,000 个节点。反向模式下，每个输入和每次涉及活动变量的算术或数学运算通常各占一个节点，纯常量不占节点。`w.nodes()` 可查看最近一次记录的输入数与运算数之和。
- `evaluate_adaptive` 对能同时处理普通数值和前向变量的标量目标，在 N ≤ 4 且限制至少为 4N 时，用 `dual<4>` 同时传播各方向的导数，只输出前 N 项。这里限制的是输入的切向分量数，不记录运算节点。其余情况使用反向模式。显式接收 `const ad::variables&` 的回调始终走反向模式。
- 每个并发任务各用一个工作区。回调可用另一工作区独立求导。`ad::var` 记录的变量只在本次回调内有效，不要把活动变量带到另一轮计算或交给其他线程。需要长期保存时取出数值或保存结果中的梯度。

<a id="callbacks"></a>

## 怎样写可求导的目标

使用 `[](const auto& p)` 和 `auto` 中间量，让输入类型随求解器变化。累加器可以用 `std::decay_t<decltype(p[0])> sum = 0;`，需包含 `<type_traits>`。样本、权重和常量可以保留为 `double`。[optlab 的拟合示例](../examples/optlab/README.md)用同一段均方误差计算支持 11 种方法。

- 支持加、减、乘、除、复合赋值和比较。比较只看数值，求导只沿实际执行的分支传播。分支交界处不保证可导。`abs(0)` 和 `fabs(0)` 采用子梯度 0。
- 数学函数用 `ad::sin(x)` 或先写 `using std::sin;` 再写 `sin(x)`。直接写 `std::sin(x)` 无法找到自动求导重载。
- 回调可直接返回求导标量，或返回包装该标量的 `cpx::result`。例如反向回调可写成 `[](const ad::variables& p) -> cpx::result<ad::var>`。返回数值常量时，梯度全为 0。
- `ad::value(x)` 取出普通数值，切断这一步的导数传播。只接受 `const std::vector<double>&` 并返回 `double` 的函数需要改写成泛型函数，或由调用方提供偏导。库不会用有限差分猜测梯度。

| 运算 | 支持的函数 |
| --- | --- |
| 指数、对数、幂和根 | `exp`、`exp2`、`expm1`、`log`、`log2`、`log10`、`log1p`、`pow`、`sqrt`、`cbrt` |
| 三角和反三角 | `sin`、`cos`、`tan`、`asin`、`acos`、`atan`、`atan2` |
| 双曲和反双曲 | `sinh`、`cosh`、`tanh`、`asinh`、`acosh`、`atanh` |
| 其他 | `abs`、`fabs`、`hypot`、`erf`、`erfc` |

### 接入只接受普通数值的外部函数

若知道外部函数的局部偏导，可用 `ad::unary(x, y, dy_dx)` 或 `ad::binary(x, z, y, dy_dx, dy_dz)` 把函数值 y 接回计算过程。偏导针对外部函数的直接输入，库会继续按链式法则传递。下面对 x² + 1 的平方求导。在 x = 2 处输出 `40`。

```cpp
#include <cpx/autodiff.hpp>
#include <iostream>

double external(double x) { return x * x + 1; }

int main() {
    namespace ad = cpx::autodiff;
    auto d = ad::derivative(2, [](auto x) {
        const double v = ad::value(x);
        auto y = ad::unary(x, external(v), 2 * v);
        return y * y;
    });
    if (!d) return 1;
    std::cout << *d << '\n';
}
```

## 出错时检查什么

失败时读取 `r.error().code`。带输出向量的接口保留原梯度。回调主动返回的错误原样传出。

| 错误码 | 常见原因 |
| --- | --- |
| `invalid_argument` | 输入为空或含非有限值，同一工作区递归调用，混用不同记录中的活动变量 |
| `invalid_data` | 函数值或最终梯度含无穷大或 NaN。例如在 0 处直接对平方根求导 |
| `too_large` | 输入个数或运算节点超过工作区上限。可先减小问题规模或查看 `w.nodes()` |

## 接入已有工程

`cpx/autodiff 0.1.0` 是 C++17 头文件库，公开依赖 `cpx/core 0.1.0`。三个原生目标和两种 Wasm 目标使用同一套接口。在 `cpx.toml` 的 `[dependencies]` 中可使用以下条目。

```toml
autodiff = { registry = "cpx", version = "^0.1.0" }
```

原生工程可用 `find_package(cpx_autodiff CONFIG REQUIRED)` 和链接目标 `cpx_autodiff::autodiff`，pkg-config 模块名为 `cpx-autodiff`。独立头文件包 `cpx-autodiff-0.1.0-headers.zip` 已包含所需依赖，解压后将 `include/` 加入头文件搜索路径即可。
