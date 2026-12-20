const NO_GROUP = 'No Group'

export const getGroupSeparator = () => {
  const separator = window.config && window.config.groupSeparator
  return separator && separator !== '{{ .UI.GroupSeparator }}' ? separator : ''
}

export const splitGroupPath = (group, separator) => {
  if (!group) return [NO_GROUP]
  if (!separator) return [group]
  const segments = group.split(separator).map(segment => segment.trim()).filter(segment => segment.length > 0)
  return segments.length > 0 ? segments : [NO_GROUP]
}

const isFailing = (item) => {
  if (!item.results || item.results.length === 0) return false
  return !item.results[item.results.length - 1].success
}

const compareNodes = (a, b) => {
  if (a.name === NO_GROUP) return 1
  if (b.name === NO_GROUP) return -1
  return a.name.localeCompare(b.name)
}

const countFailing = (node) => {
  const own = node.endpoints.filter(isFailing).length + node.suites.filter(isFailing).length
  return node.children.reduce((total, child) => total + child.failingCount, own)
}

export const buildGroupTree = (endpoints, suites, separator) => {
  const roots = []
  const nodesByPath = new Map()
  const getNode = (group) => {
    const segments = splitGroupPath(group, separator)
    let siblings = roots
    let node = null
    segments.forEach((segment, index) => {
      const path = segments.slice(0, index + 1).join(separator || '')
      node = nodesByPath.get(path)
      if (!node) {
        node = { name: segment, path, endpoints: [], suites: [], children: [], failingCount: 0 }
        nodesByPath.set(path, node)
        siblings.push(node)
      }
      siblings = node.children
    })
    return node
  }
  endpoints.forEach(endpoint => getNode(endpoint.group).endpoints.push(endpoint))
  suites.forEach(suite => getNode(suite.group).suites.push(suite))
  const finalize = (nodes) => {
    nodes.sort(compareNodes)
    nodes.forEach(node => {
      finalize(node.children)
      node.failingCount = countFailing(node)
    })
    return nodes
  }
  return finalize(roots)
}
