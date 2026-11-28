# 单服务模块边界

已落地：config负责环境校验；app负责Hertz传输与关闭；store负责连接与显式迁移；checkpoint是Runtime存储适配器，按可信用户/Run绑定并加密，不能由模型指定任意租户。

后续按MVP增加agent、task、memory、permission、tool、device、jobs、delivery模块。App Commands组织跨模块PostgreSQL事务；依赖使用消费方小接口和共享契约，避免Go包互相导入。包边界不提供操作系统安全隔离。模型不直接访问Repository或数据库。

experiments/recovery是本地无副作用实验CLI，不是第二个服务，不挂HTTP路由，也不是正式Main或主动Agent。
