package egraph

import (
	"math/bits"
	"unsafe"
)

const (
	pageBits = 11
	pageSize = 1 << pageBits
	// The first pages are smaller, for most graphs of a test or of a cache that
	// has just begun have few rows: the first has 1<<firstBits rows, and each
	// after it as many as all before it, up to row pageSize.
	firstBits  = 4
	firstPages = pageBits - firstBits + 1
)

// pageOf returns the page that has row i, and where.
func pageOf(i uint32) (page, at uint32) {
	if i >= pageSize {
		return i>>pageBits + firstPages - 1, i & (pageSize - 1)
	}
	page = uint32(bits.Len32(i >> firstBits))
	return page, i - firstOf(page)
}

// firstOf returns the first row of one of the first pages.
func firstOf(page uint32) uint32 {
	return 1 << (firstBits - 1) << page &^ (1<<firstBits - 1)
}

// rowsOf returns the first row of a page, and that of the one after it.
func rowsOf(page uint32) (first, end uint32) {
	if page >= firstPages {
		first = (page - firstPages + 1) << pageBits
		return first, first + pageSize
	}
	return firstOf(page), 1 << firstBits << page
}

// column is a growable array of rows in pages, so that growing copies nothing.
// Row 0 is never handed out: a 0 that names a row means none. T holds no
// pointers.
type column[T any] struct {
	pages [][]T
	// n is one more than the highest row. A store's numbers can be far apart
	// (Loader), and then the pages between them, with gaps rows, aren't there.
	// They are filled before the column grows, so no number is above a store's
	// highest until all below it are used. Every page before gap is there.
	n, gaps, gap uint32
	// free are the rows to use again, the last first.
	free []uint32
	// While hold is set, rows that are dropped wait in held: a number names one
	// thing, or nothing, until hold is cleared. The first of them, before, were
	// dropped in an earlier hold.
	hold   bool
	held   []uint32
	before int
}

// beginHold sets hold. It leaves free and held as they are, which others can be
// reading.
func (c *column[T]) beginHold() { c.hold, c.before = true, len(c.held) }

func (c *column[T]) at(i uint32) *T {
	page, at := pageOf(i)
	return &c.pages[page][at]
}

// has reports whether there is a row i, used or free.
func (c *column[T]) has(i uint32) bool {
	page, _ := pageOf(i)
	return i != 0 && i < c.n && c.pages[page] != nil
}

// next returns the row after i, used or free, or 0 after the last.
func (c *column[T]) next(i uint32) uint32 {
	for i++; i < c.n; {
		page, _ := pageOf(i)
		if c.pages[page] != nil {
			return i
		}
		_, i = rowsOf(page)
	}
	return 0
}

// add returns a zeroed row.
func (c *column[T]) add() uint32 {
	waited := len(c.held)
	if c.hold {
		waited = c.before
	}
	if waited > 0 {
		c.free = append(c.free, c.held[:waited]...)
		c.held, c.before = append([]uint32(nil), c.held[waited:]...), 0
	}
	if len(c.free) == 0 && c.gaps > 0 {
		c.fill()
	}
	if n := len(c.free); n > 0 {
		i := c.free[n-1]
		c.free = c.free[:n-1]
		return i
	}
	return c.grow(1)
}

// fill makes the first page that isn't there, whose rows are free then.
func (c *column[T]) fill() {
	for c.pages[c.gap] != nil {
		c.gap++
	}
	c.pages[c.gap] = newPage[T](c.gap)
	first, end := rowsOf(c.gap)
	c.gaps -= end - first
	for i := end - 1; i >= first; i-- { // never row 0, whose page a load makes
		c.free = append(c.free, i)
	}
}

// grow returns the first of k new rows in a row, zeroed.
func (c *column[T]) grow(k uint32) uint32 {
	i := max(c.n, 1)
	if uint64(i)+uint64(k) > 1<<31 {
		panic("egraph: a column has no more than 2^31 rows")
	}
	c.n = i + k
	for last, _ := pageOf(c.n - 1); uint32(len(c.pages)) <= last; {
		c.pages = append(c.pages, newPage[T](uint32(len(c.pages))))
	}
	return i
}

func newPage[T any](page uint32) []T {
	first, end := rowsOf(page)
	return make([]T, end-first)
}

// drop frees a row.
func (c *column[T]) drop(i uint32) {
	var zero T
	*c.at(i) = zero
	if c.hold {
		c.held = append(c.held, i)
		return
	}
	c.free = append(c.free, i)
}

// used is how many rows are in use.
func (c *column[T]) used() int {
	return int(max(c.n, 1)-1-c.gaps) - len(c.free) - len(c.held)
}

// bytes is the memory the column takes.
func (c *column[T]) bytes() int64 {
	var row T
	rows, _ := rowsOf(uint32(len(c.pages)))
	return int64(rows-c.gaps)*int64(unsafe.Sizeof(row)) + int64(cap(c.free)+cap(c.held))*4 +
		int64(cap(c.pages))*int64(unsafe.Sizeof([]T{}))
}

// runs are rows in runs of any length, which are read one row at a time, since
// a run can cross from one page to the next.
type runs[T any] struct {
	rows column[T]
	// free are the first rows of the free runs of each length (roomFor).
	free map[uint32][]uint32
	idle int // the rows in them
}

// roomFor is how many rows a run of n takes. A long one has up to an eighth more, since what
// a run leaves free is only for others of its length: one that gets longer by a few rows at a
// time would leave a run of each length behind.
func roomFor(n uint32) uint32 {
	if n <= 16 {
		return n
	}
	step := uint32(1) << (bits.Len32(n-1) - 4)
	return (n + step - 1) &^ (step - 1)
}

func (r *runs[T]) at(i uint32) *T { return r.rows.at(i) }

// add returns the first of n zeroed rows, or 0 for none.
func (r *runs[T]) add(n uint32) uint32 {
	if n == 0 {
		return 0
	}
	n = roomFor(n)
	if free := r.free[n]; len(free) > 0 {
		i := free[len(free)-1]
		if len(free) == 1 {
			delete(r.free, n)
		} else {
			r.free[n] = free[:len(free)-1]
		}
		r.idle -= int(n)
		return i
	}
	return r.rows.grow(n)
}

// drop frees the run of n rows that begins at i.
func (r *runs[T]) drop(i, n uint32) {
	if n == 0 {
		return
	}
	n = roomFor(n)
	var zero T
	for k := range n {
		*r.at(i + k) = zero
	}
	if r.free == nil {
		r.free = make(map[uint32][]uint32)
	}
	r.free[n] = append(r.free[n], i)
	r.idle += int(n)
}

func (r *runs[T]) used() int { return r.rows.used() - r.idle }

func (r *runs[T]) bytes() int64 {
	n := r.rows.bytes()
	for _, free := range r.free {
		n += int64(cap(free)) * 4
	}
	return n
}
