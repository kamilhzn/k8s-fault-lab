# 场景文件格式设计

```yaml
# scenarios/scene_test.yaml
apiVersion: faultlab/v1   # 版本号
kind: Scenario   # 种类就是常见模拟
metadata:    # 元文件，主要用于描述
  name: cascade-failure
  description: "模拟"延迟升高导致超时，进而引发 Pod 重启"的级联故障"

spec:
  namespace: faultlab  # 模拟下的命名空间
  selector: app=probe  # 过滤条件
  
  stages:  # 分阶段，按序执行，每个阶段对应fl的一条命令
    - name: "注入网络延迟"   
      action: netem
      duration: 30s
      params:
        delay: 200ms
        jitter: 50ms
        
    - name: "观察"
      action: wait
      duration: 10s
      
    - name: "杀掉一个 Pod"
      action: podkill
      params:
        one: true
        
    - name: "恢复网络"
      action: recover
      duration: 5s
```

**设计要点**：

| 要点 | 原因 |
|---|---|
| `stages` 是数组 | 支持顺序执行多阶段 |
| 每阶段有 `duration` | 需要"等一会儿"而不是立刻下一步 |
| `action` 是枚举 | 便于扩展（未来加 cpu、dns、disk） |
| `params` 是 map | 不同 action 参数不同，用 map 灵活 |