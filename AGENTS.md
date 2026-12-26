# 接续 Bucketport

从[产品设计](docs/PRODUCT.md)、[维护入口](docs/MAINTENANCE.md)和[设计取舍](decisions.md)接续。main 维护当前通用实现。README 的下载链接指向正式 Release。终端使用与 AI Skill 按执行端实际安装版本判断。系统部署使用[管理员手册](docs/ADMIN.md)，部署方持有站点参数和身份状态。

按任务选读[文件操作](docs/USER.md)、[接口](docs/INTERFACE.md)、[整包操作](docs/BUNDLE.md)、[格式](docs/FORMAT.md)、[布局](docs/LAYOUT.md)、[训练](docs/TRAINING.md)、[Python](docs/PYTHON.md)。速查页从 QUICKSTART.md 生成。技能只引用发行内已登记资料。修改合同、实现、手册、补全和相关测试应一次完成。

离线起点为 `go test -race -count=1 ./...`、`go vet ./...`、`PYTHONPATH=python python3 -m unittest discover -s tests -p test_python.py`、`python3 scripts/render-guide.py --check`。按[验收](docs/ACCEPTANCE.md)选附加范围。live 测试使用临时前缀和隔离站点，先读脚本和清理范围。发布用 scripts/release.sh 和跨平台 CI，版本号相同的已发布包不替换。

接手先核对客户端、服务与挂载进程、安装回执和未完成事务。继承已有决定，改变产品取舍需说明依据、代价与退路并取得明确同意。退出交接源提交、发行与部署、验收、未完成事项及恢复条件。不得据历史授权重新删除数据。
