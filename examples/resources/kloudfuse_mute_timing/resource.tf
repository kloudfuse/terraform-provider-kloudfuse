# Hold back notifications at weekends and overnight (Pacific time).
resource "kloudfuse_mute_timing" "weekends" {
  name = "weekends"

  interval {
    weekdays = ["saturday", "sunday"]
  }

  interval {
    times {
      start = "22:00"
      end   = "24:00"
    }
    location = "America/Los_Angeles"
  }
}
