package policy

// 路径搜索（13 §3.2）：非负代价 Dijkstra（基线）与 A*（主策略，静态可达代价下界
// 保证可采纳）。保护资源（实占/未知）所在边视为封路。同层按边 ID 稳定排序，
// 保证输入顺序无关的确定性结果。

import (
	"container/heap"
	"sort"
	"time"

	"rcs.local/runtime/internal/core/policy/contract"
)

// maxSearchSteps 是单次搜索步数上限（有界搜索，13 §3.2）。
const maxSearchSteps = 5000

// blockedEdges 返回保护资源集合：实占/未知状态的资源所在边封路（03 §3.3）。
func blockedEdges(snap *contract.Snapshot) map[string]bool {
	blocked := make(map[string]bool)
	for rid, rv := range snap.Resources {
		if rv.State == "OCCUPIED" || rv.State == "UNKNOWN" {
			blocked[rid] = true
		}
	}
	return blocked
}

// PathCost 返回 start→goal 的最短路径代价（核心评分用，无路径返回 ok=false）。
func PathCost(snap *contract.Snapshot, start, goal, machineType string, blocked map[string]bool) (time.Duration, bool) {
	path := dijkstra(snap, start, goal, machineType, blocked)
	if path == nil {
		return 0, false
	}
	var total time.Duration
	for _, e := range path {
		total += e.Cost
	}
	return total, true
}

// adjList 构建按边 ID 稳定排序的邻接表（过滤封路与车型限制）。
func adjList(snap *contract.Snapshot, machineType string, blocked map[string]bool) map[string][]*contract.GraphEdge {
	adj := make(map[string][]*contract.GraphEdge)
	for _, e := range snap.GraphEdges {
		if blocked[e.ResourceID] {
			continue
		}
		if e.MachineType != "" && e.MachineType != machineType {
			continue
		}
		adj[e.StartNode] = append(adj[e.StartNode], e)
	}
	for _, es := range adj {
		sort.Slice(es, func(i, j int) bool { return es[i].EdgeID < es[j].EdgeID })
	}
	return adj
}

// dijkstra 非负代价最短路径（start == goal 返回空路径）。
func dijkstra(snap *contract.Snapshot, start, goal, machineType string, blocked map[string]bool) []*contract.GraphEdge {
	if start == goal {
		return []*contract.GraphEdge{}
	}
	adj := adjList(snap, machineType, blocked)
	dist := map[string]time.Duration{start: 0}
	prevEdge := make(map[string]string) // 到达节点使用的边
	h := &distHeap{{node: start, dist: 0}}
	heap.Init(h)
	steps := 0
	for h.Len() > 0 {
		steps++
		if steps > maxSearchSteps {
			return nil
		}
		it := heap.Pop(h).(*distItem)
		if d, ok := dist[it.node]; ok && it.dist > d {
			continue
		}
		if it.node == goal {
			break
		}
		for _, e := range adj[it.node] {
			nd := it.dist + e.Cost
			if d, ok := dist[e.EndNode]; !ok || nd < d {
				dist[e.EndNode] = nd
				prevEdge[e.EndNode] = e.EdgeID
				heap.Push(h, &distItem{node: e.EndNode, dist: nd})
			}
		}
	}
	if _, ok := prevEdge[goal]; !ok {
		return nil
	}
	var path []*contract.GraphEdge
	node := goal
	for node != start {
		eid := prevEdge[node]
		e := snap.GraphEdges[eid]
		path = append([]*contract.GraphEdge{e}, path...)
		node = e.StartNode
	}
	return path
}

// staticHeuristic 计算目标可达代价下界：在静态图（未封路）上从目标反向搜索的
// 最短代价（可采纳启发式，A* 使用）。
func staticHeuristic(snap *contract.Snapshot, goal, machineType string) map[string]time.Duration {
	// 反向边建图：node → 可到达该节点的边列表。
	reverse := make(map[string][]*contract.GraphEdge)
	for _, e := range snap.GraphEdges {
		if e.MachineType != "" && e.MachineType != machineType {
			continue
		}
		reverse[e.EndNode] = append(reverse[e.EndNode], e)
	}
	dist := map[string]time.Duration{goal: 0}
	h := &distHeap{{node: goal, dist: 0}}
	heap.Init(h)
	steps := 0
	for h.Len() > 0 {
		steps++
		if steps > maxSearchSteps {
			break
		}
		it := heap.Pop(h).(*distItem)
		if d, ok := dist[it.node]; ok && it.dist > d {
			continue
		}
		for _, e := range reverse[it.node] {
			nd := it.dist + e.Cost
			if d, ok := dist[e.StartNode]; !ok || nd < d {
				dist[e.StartNode] = nd
				heap.Push(h, &distItem{node: e.StartNode, dist: nd})
			}
		}
	}
	return dist
}

// aStar 静态可达代价下界的 A* 搜索（与 Dijkstra 相同的有界步数）。
func aStar(snap *contract.Snapshot, start, goal, machineType string, blocked map[string]bool) []*contract.GraphEdge {
	if start == goal {
		return []*contract.GraphEdge{}
	}
	h := staticHeuristic(snap, goal, machineType)
	adj := adjList(snap, machineType, blocked)
	dist := map[string]time.Duration{start: 0}
	prevEdge := make(map[string]string)
	// f = 实际代价 + 启发式。
	pq := &distHeap{{node: start, dist: h[start]}}
	heap.Init(pq)
	steps := 0
	for pq.Len() > 0 {
		steps++
		if steps > maxSearchSteps {
			return nil
		}
		it := heap.Pop(pq).(*distItem)
		if it.node == goal {
			break
		}
		cur := dist[it.node]
		for _, e := range adj[it.node] {
			nd := cur + e.Cost
			if d, ok := dist[e.EndNode]; !ok || nd < d {
				dist[e.EndNode] = nd
				prevEdge[e.EndNode] = e.EdgeID
				heap.Push(pq, &distItem{node: e.EndNode, dist: nd + h[e.EndNode]})
			}
		}
	}
	if _, ok := prevEdge[goal]; !ok {
		return nil
	}
	var path []*contract.GraphEdge
	node := goal
	for node != start {
		eid := prevEdge[node]
		e := snap.GraphEdges[eid]
		path = append([]*contract.GraphEdge{e}, path...)
		node = e.StartNode
	}
	return path
}

// ---------- Dijkstra 优先队列 ----------

type distItem struct {
	node string
	dist time.Duration
	idx  int
}

type distHeap []*distItem

func (h distHeap) Len() int           { return len(h) }
func (h distHeap) Less(i, j int) bool { return h[i].dist < h[j].dist }
func (h distHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].idx = i
	h[j].idx = j
}
func (h *distHeap) Push(x any) {
	it := x.(*distItem)
	it.idx = len(*h)
	*h = append(*h, it)
}
func (h *distHeap) Pop() any {
	old := *h
	n := len(old)
	it := old[n-1]
	old[n-1] = nil
	*h = old[:n-1]
	return it
}
