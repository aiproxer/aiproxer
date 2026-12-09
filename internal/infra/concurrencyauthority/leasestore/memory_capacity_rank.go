package leasestore

import (
	"strings"
	"time"
)

// A deadline rank keeps the number of future leases available to replay
// without physically expiring rows or remembering the last observation time.
type leaseRankNode struct {
	entry       expiryEntry
	left, right *leaseRankNode
	height      int
	size        int
}

func countFuture(node *leaseRankNode, now time.Time) int {
	count := 0
	for node != nil {
		if now.Before(node.entry.deadline) {
			count += 1 + rankSize(node.right)
			node = node.left
		} else {
			node = node.right
		}
	}
	return count
}

func compareRankEntries(a, b expiryEntry, wallOrder bool) int {
	if wallOrder {
		a.deadline = a.deadline.Round(0)
	}
	if cmp := a.deadline.Compare(b.deadline); cmp != 0 {
		return cmp
	}
	return strings.Compare(a.key, b.key)
}

func insertRank(node *leaseRankNode, entry expiryEntry, wallOrder bool) *leaseRankNode {
	if node == nil {
		return &leaseRankNode{entry: entry, height: 1, size: 1}
	}
	if compareRankEntries(entry, node.entry, wallOrder) < 0 {
		node.left = insertRank(node.left, entry, wallOrder)
	} else {
		node.right = insertRank(node.right, entry, wallOrder)
	}
	return balanceRank(node)
}

func removeRank(node *leaseRankNode, entry expiryEntry, wallOrder bool) *leaseRankNode {
	if node == nil {
		return nil
	}
	switch cmp := compareRankEntries(entry, node.entry, wallOrder); {
	case cmp < 0:
		node.left = removeRank(node.left, entry, wallOrder)
	case cmp > 0:
		node.right = removeRank(node.right, entry, wallOrder)
	default:
		if node.left == nil {
			return node.right
		}
		if node.right == nil {
			return node.left
		}
		successor := node.right
		for successor.left != nil {
			successor = successor.left
		}
		node.entry = successor.entry
		node.right = removeRank(node.right, successor.entry, wallOrder)
	}
	return balanceRank(node)
}

func balanceRank(node *leaseRankNode) *leaseRankNode {
	updateRank(node)
	switch delta := rankHeight(node.left) - rankHeight(node.right); {
	case delta > 1:
		if rankHeight(node.left.left) < rankHeight(node.left.right) {
			node.left = rotateRankLeft(node.left)
		}
		return rotateRankRight(node)
	case delta < -1:
		if rankHeight(node.right.right) < rankHeight(node.right.left) {
			node.right = rotateRankRight(node.right)
		}
		return rotateRankLeft(node)
	default:
		return node
	}
}

func rotateRankLeft(node *leaseRankNode) *leaseRankNode {
	next := node.right
	node.right, next.left = next.left, node
	updateRank(node)
	updateRank(next)
	return next
}

func rotateRankRight(node *leaseRankNode) *leaseRankNode {
	next := node.left
	node.left, next.right = next.right, node
	updateRank(node)
	updateRank(next)
	return next
}

func updateRank(node *leaseRankNode) {
	node.height = 1 + max(rankHeight(node.left), rankHeight(node.right))
	node.size = 1 + rankSize(node.left) + rankSize(node.right)
}

func rankHeight(node *leaseRankNode) int {
	if node == nil {
		return 0
	}
	return node.height
}

func rankSize(node *leaseRankNode) int {
	if node == nil {
		return 0
	}
	return node.size
}
