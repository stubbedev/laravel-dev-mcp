package watch

// Fanout delivers every batch from batches to n consumers, each on its own
// channel. A batch a consumer has not received yet absorbs later ones, as on
// Start's channel, so a busy consumer loses no change and holds up no other.
// Every channel is closed once batches is.
func Fanout(batches <-chan Batch, n int) []<-chan Batch {
	outs := make([]chan Batch, n)
	views := make([]<-chan Batch, n)

	for i := range outs {
		outs[i] = make(chan Batch, 1)
		views[i] = outs[i]
	}

	go func() {
		defer func() {
			for _, out := range outs {
				close(out)
			}
		}()

		for batch := range batches {
			for _, out := range outs {
				Deliver(out, batch)
			}
		}
	}()

	return views
}
